"""What the container writes to its log and answers on an error never holds a patient, a study or a part of the request: only
counts, technical facts and error types.

The data are invented; every identifying value of them holds the marker SENTINEL or 98765. Each path of a prediction is run and
everything written to stdout, stderr and the log records is searched for the marker."""
from __future__ import annotations

import ast
import asyncio
import base64
import json
import logging
import os
import re
import subprocess
import sys
from io import BytesIO
from pathlib import Path

import pydicom
import pytest
from pydicom.dataset import FileDataset, FileMetaDataset
from pydicom.uid import ExplicitVRLittleEndian

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import logic
from logic import CustomPredictionService
from test_render_report import client  # noqa: F401  (fixture)
from utils.private_log import error_kind

SECRET = "SENTINEL"  # in every value below that would identify a patient or a study; UIDs and dates start with DIGITS
DIGITS = "98765"


def run_dicom(**changes) -> bytes:
    """An invented angiogram of 4 frames of 16x16, with the marker in every identifying element."""
    meta = FileMetaDataset()
    meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.12.1"
    meta.MediaStorageSOPInstanceUID = f"1.2.{DIGITS}.3"
    meta.TransferSyntaxUID = ExplicitVRLittleEndian
    ds = FileDataset(None, {}, file_meta=meta, preamble=b"\0" * 128)
    ds.SOPClassUID = meta.MediaStorageSOPClassUID
    ds.StudyInstanceUID, ds.SeriesInstanceUID, ds.SOPInstanceUID = f"1.2.{DIGITS}.1", f"1.2.{DIGITS}.2", f"1.2.{DIGITS}.3"
    ds.PatientName, ds.PatientID, ds.PatientBirthDate = f"{SECRET}^Name", f"{SECRET}-ID", "98765432"
    ds.AccessionNumber, ds.InstitutionName, ds.ReferringPhysicianName = f"{SECRET}-A", f"{SECRET} site", f"{SECRET}^Doctor"
    ds.StudyDescription, ds.SeriesDescription, ds.OperatorsName = f"{SECRET} study", f"{SECRET} series", f"{SECRET}^Operator"
    ds.SeriesNumber, ds.InstanceNumber, ds.SeriesTime, ds.Modality = int(DIGITS + "1"), int(DIGITS + "2"), "101010", "XA"
    ds.Rows, ds.Columns, ds.NumberOfFrames, ds.SamplesPerPixel = 16, 16, 4, 1
    ds.BitsAllocated, ds.BitsStored, ds.HighBit, ds.PixelRepresentation = 8, 8, 7, 0
    ds.PhotometricInterpretation = "MONOCHROME2"
    ds.PixelData = bytes(range(256)) * 4
    for name, value in changes.items():
        if value is None:
            delattr(ds, name)
        else:
            setattr(ds, name, value)
    out = BytesIO()
    pydicom.dcmwrite(out, ds)
    return out.getvalue()


def body(*files, mode="JSON") -> dict:
    """A predict request, with the marker in the metadata too."""
    encoded = [f if isinstance(f, str) else base64.b64encode(f).decode() for f in files]
    return {"seriesInstanceImages": {f"{DIGITS}{i}": {f"{DIGITS}7": f} for i, f in enumerate(encoded)},
            "seriesInstanceMetadata": {"1": {"PatientName": f"{SECRET}^Name", "SeriesInstanceUID": f"1.2.{DIGITS}.2"}},
            "additionalMetadata": {"patient": f"{SECRET}-ID"}, "outputMode": mode}


@pytest.fixture
def logged(capfd, caplog):
    """Everything written so far to stdout, stderr and the log records."""
    caplog.set_level(logging.DEBUG)

    def read() -> str:
        out, err = capfd.readouterr()
        return "\n".join([out, err, caplog.text])
    return read


def assert_private(text: str) -> None:
    assert SECRET not in text and DIGITS not in text, text


def leak(*args, **kwargs):
    raise ValueError(f"cannot read {SECRET}^Name of 1.2.{DIGITS}.2")


@pytest.fixture
def service(monkeypatch):
    """The real predict up to the network, without weights or GPU."""
    from types import SimpleNamespace
    import torch

    class Network(torch.nn.Linear):
        groups = ()

    config = json.loads((ROOT / "models/config.json").read_text(encoding="utf-8"))
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    monkeypatch.setattr(CustomPredictionService, "model_config", config, raising=False)
    monkeypatch.setattr(CustomPredictionService, "models", {"deepcoro_jepa": Network(1, 1)}, raising=False)
    monkeypatch.setattr("torch.cuda.is_available", lambda: False)
    monkeypatch.setitem(sys.modules, "integrated_data", SimpleNamespace(load_video_clip=lambda path, sampling: path))
    monkeypatch.setitem(sys.modules, "integrated_study", SimpleNamespace(measured_forward=lambda *a, **k: leak()))
    return monkeypatch


def predict(client, *files, mode="JSON"):
    return client.post("/inference/predict", json=body(*files, mode=mode))


@pytest.mark.parametrize("mode", ["JSON", "HTML"])
@pytest.mark.parametrize("file, said", [
    ("not base64 " + SECRET, ""), (f"{SECRET}^Name".encode() * 20, ""),
    (b"\0" * 128 + b"DICM" + f"{SECRET}^Name 1.2.{DIGITS}.2".encode() * 9, "dicom_to_avi error: "),
    (run_dicom(PhotometricInterpretation=f"{SECRET} 1"), ""),
    (run_dicom(PhotometricInterpretation=None), "dicom_to_avi error: "),
    (run_dicom(Rows=4000), "dicom_to_avi error: "), (run_dicom(PixelData=b"\1\2" * 9), "dicom_to_avi error: ")],
    ids=["not-base64", "not-dicom", "malformed", "photometric", "no-photometric", "too-large", "short-pixels"])
def test_an_instance_that_cannot_be_read(client, service, logged, file, said, mode):
    predict(client, file, mode=mode)
    text = logged()
    assert said in text, text
    assert_private(text)


@pytest.mark.parametrize("where, said", [("_read_dicom", "dcmread failed: ValueError (test_private_logs.py:"),
                                         ("decode_pixel_array", "dicom_to_avi error: ValueError (test_private_logs.py:")])
def test_an_error_that_quotes_a_value(client, service, logged, where, said):
    service.setattr(logic, where, leak)
    predict(client, run_dicom())
    text = logged()
    assert said in text, text
    assert_private(text)


def test_a_video_that_cannot_be_loaded(client, service, logged):
    service.setattr(sys.modules["integrated_data"], "load_video_clip", leak)
    predict(client, run_dicom())
    text = logged()
    assert "load_video_clip failed: ValueError" in text, text
    assert_private(text)


def test_an_error_of_the_network(client, service, logged):
    """The run is read and given to the network, whose error is not caught by the service: predict answers 500."""
    from contextlib import nullcontext
    service.setattr(logic, "capture_pooling", lambda model: nullcontext({}))
    assert predict(client, run_dicom()).status_code == 500
    assert_private(logged())


def test_an_error_of_the_side_attention(client, service, logged):
    from contextlib import nullcontext
    service.setattr(logic, "capture_pooling", lambda model: nullcontext({}))
    service.setattr(logic, "side_attention", leak)
    service.setattr(sys.modules["integrated_study"], "measured_forward", lambda *a, **k: {})
    service.setattr(CustomPredictionService, "postprocess", staticmethod(lambda *a, **k: {"segments": {}}))
    service.setattr(CustomPredictionService, "explanations", staticmethod(lambda *a, **k: []))
    preds = CustomPredictionService()._run_inference([pydicom.dcmread(BytesIO(run_dicom()))], {f"1.2.{DIGITS}.3": "Left Coronary"})
    assert "side_attention" not in preds
    text = logged()
    assert "side attention failed: ValueError" in text
    assert_private(text)


def test_an_error_of_the_explanations(logged, monkeypatch):
    monkeypatch.setattr(logic, "explain_segments", leak)
    assert CustomPredictionService.explanations(None, {}, [], [], {"segments": {}}, 224) == []
    text = logged()
    assert "explainability failed: ValueError" in text
    assert_private(text)


def test_an_error_while_a_stored_result_is_drawn(client, logged, monkeypatch):
    import main
    monkeypatch.setattr(main, "predictions_of", leak)
    assert client.post("/inference/render-report", json={"result": {"diagnosis": SECRET}}).status_code == 422
    text = logged()
    assert "render-report failed: ValueError" in text
    assert_private(text)


# -- the answers on an error ------------------------------------------------------------------------------------------------------

@pytest.mark.parametrize("mode", ["JSON", "HTML"])
def test_an_error_of_the_prediction_is_answered_without_its_text(client, service, logged, mode):
    service.setattr(CustomPredictionService, f"_handle_{mode.lower()}_output", leak)
    answer = predict(client, run_dicom(), mode=mode)
    assert answer.status_code == 500
    assert (answer.json()["errorCode"], answer.json()["message"]) == ("PROCESSING_ERROR", f"Error processing {mode} output: ValueError")
    text = logged()
    assert f"Error processing {mode} output: ValueError (test_private_logs.py:" in text
    assert_private(text + answer.text)


def test_an_answer_that_cannot_be_written_is_an_error_without_its_text(client, service, logged):
    """An error after the prediction was left to uvicorn, which logs its text."""
    async def not_json(self, request):
        return {"predictions": float("nan"), "diagnosis": SECRET, "modelRecommendations": None}

    async def not_a_result(self, request):
        return {"predictions": {}, "diagnosis": [SECRET], "modelRecommendations": None}
    for handler in (not_json, not_a_result):
        service.setattr(CustomPredictionService, "_handle_json_output", handler)
        answer = predict(client, run_dicom())
        assert answer.status_code == 500 and answer.json()["errorCode"] == "PROCESSING_ERROR"
        text = logged()
        assert "Error in predict: " in text
        assert_private(text + answer.text)


@pytest.mark.parametrize("change", [
    {"seriesInstanceImages": {SECRET: {"1": "x"}}}, {"seriesInstanceImages": {"1": {"1": {"PatientName": SECRET}}}},
    {"seriesInstanceMetadata": f"{SECRET}^Name"}, {"outputMode": {"PatientID": SECRET}}, {"outputMode": None}])
def test_a_request_of_another_shape_is_refused_without_repeating_it(client, service, logged, change):
    answer = client.post("/inference/predict", json={**body(run_dicom()), **change})
    assert answer.status_code == 422 and answer.json()["errorCode"] == "INVALID_REQUEST" and answer.json()["success"] is False
    assert_private(logged() + answer.text)


def test_a_body_that_is_not_json_is_refused_without_repeating_it(client, service, logged):
    answer = client.post("/inference/predict", content=f'{{"PatientName": "{SECRET}'.encode(), headers={"content-type": "application/json"})
    assert answer.status_code == 422
    assert_private(logged() + answer.text)


def test_an_output_mode_that_does_not_exist_is_not_repeated(client, service, logged):
    answer = predict(client, run_dicom(), mode=f"{SECRET}^Name")
    assert answer.status_code == 400 and answer.json()["errorCode"] == "UNSUPPORTED_OUTPUT_MODE"
    assert answer.json()["data"]["supportedModes"] == ["HTML", "JSON"]
    assert_private(logged() + answer.text)


def test_a_model_that_cannot_be_loaded_or_stopped(client, logged, monkeypatch):
    """The text of the error reaches neither the log, nor the answer of predict, nor those of utils/model_lifecycle.py."""
    import main
    monkeypatch.setattr(CustomPredictionService, "is_initialized", False)
    monkeypatch.chdir(ROOT)
    monkeypatch.setattr(logic.json, "load", leak)
    answer = predict(client, run_dicom())
    assert answer.status_code == 500
    assert (answer.json()["errorCode"], answer.json()["message"]) == ("MODEL_ERROR", "The model could not be loaded")
    with pytest.raises(Exception) as failed:
        asyncio.run(main.model_lifecycle.load())
    assert str(failed.value) == "Failed to load model: ValueError"
    state = json.dumps(asyncio.run(main.model_lifecycle.runtime()))
    text = logged()
    assert "load_model failed: ValueError (test_private_logs.py:" in text
    assert_private(text + answer.text + state)


@pytest.mark.parametrize("result", [
    {f"{SECRET}": 1}, {"predictions": {f"{SECRET}": SECRET}, "diagnosis": SECRET, "modelRecommendations": {SECRET: SECRET}},
    {"predictions": {"n_videos": 1, "encoder_passes": 1, "segments": {SECRET: {}}}}, {"predictions": {"model_version": SECRET}},
    {"predictions": {"n_videos": 1, "encoder_passes": 1, "lesion_thresholds": {"operating_point": SECRET, SECRET: 1}}}])
def test_a_stored_result_that_is_refused_is_not_repeated(client, logged, result):
    answer = client.post("/inference/render-report", json={"result": result})
    assert answer.status_code == 422 and answer.json()["errorCode"] == "INVALID_RESULT"
    assert_private(logged() + answer.text)


@pytest.mark.parametrize("raw", [f'{{"result": {SECRET}', '{"result": NaN}', "[" * 60000, "\xff"], ids=["cut", "nan", "deep", "latin"])
def test_a_report_body_that_is_not_json(client, logged, raw):
    answer = client.post("/inference/render-report", content=raw.encode("latin-1"))
    assert answer.status_code == 422
    assert_private(logged() + answer.text)


SHARED = {"utils/model_lifecycle.py", "utils/dicom_pixels.py", "utils/resource_config.py"}


@pytest.mark.parametrize("path", ["logic.py", "main.py", *sorted(f"utils/{p.name}" for p in (ROOT / "utils").glob("*.py"))])
def test_no_answer_formats_an_exception(path):
    """str(e) and {e} appear nowhere but in
    the refusal of a stored result, whose text is written by report_input.py and repeats nothing of it, and
    the files that are the same in every container: model_lifecycle.py gets errors without a text (without_error_text), the errors of
    dicom_pixels.py are printed with error_kind, and resource_config.py reads the metadata of the image, not a request."""
    lines = (ROOT / path).read_text(encoding="utf-8").splitlines()
    found = [x.strip() for x in lines if re.search(r"(?:str|repr)\((?:e2?|exc|err|error|failed)\)|\{(?:e2?|exc|err|error|failed)(?:!r|!s)?\}", x)]
    allowed = {"main.py": 'message=f"Cannot render this result: {e}").to_response()'}.get(path)
    assert path in SHARED or [x for x in found if x != allowed] == []


def test_load_and_stop_give_no_error_text():
    tree = ast.parse((ROOT / "logic.py").read_text(encoding="utf-8"))
    functions = [f for f in ast.walk(tree) if isinstance(f, ast.FunctionDef) and f.name in ("load_model", "stop_model")]
    assert functions and all("without_error_text" in map(ast.unparse, f.decorator_list) for f in functions)


# what a log line may not format: a dataset, a request, its parts, or an exception; their len() or type() is fine
PRIVATE_NAMES = {"dicom", "dicoms", "ds", "dataset", "datasets", "d", "request", "payload", "body", "raw", "b64", "dicom_data", "dicom_base64",
                 "kept", "clip_dicoms", "views", "metadata", "series_number", "instance_number", "dicom_name", "name", "header",
                 "e", "e2", "exc", "err", "error"}
SAFE_CALLS = {"len", "type", "error_kind"}


def logged_private_names(source: str, startup=("load_model_info", "load_model")) -> list[str]:
    """The names of PRIVATE_NAMES given to print, a logger, traceback or warnings, outside SAFE_CALLS."""
    tree = ast.parse(source)
    skipped = {id(n) for f in ast.walk(tree) if isinstance(f, ast.FunctionDef) and f.name in startup for n in ast.walk(f)}
    found = []

    def visit(node):
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id in SAFE_CALLS:
            return
        if isinstance(node, ast.Name) and node.id in PRIVATE_NAMES or isinstance(node, ast.Attribute) and node.attr.startswith("seriesInstance"):
            found.append(ast.unparse(node))
        for child in ast.iter_child_nodes(node):
            visit(child)

    for call in ast.walk(tree):
        if isinstance(call, ast.Call) and id(call) not in skipped:
            to = ast.unparse(call.func)
            if to in ("print", "pprint", "pprint.pprint", "sys.stdout.write", "sys.stderr.write", "warnings.warn") or re.match(
                    r"(logging|log|logger|_logger|traceback)\.(?!getLogger|extract_tb)\w+$", to):
                for argument in [*call.args, *(k.value for k in call.keywords)]:
                    visit(argument)
                if to.startswith("traceback.") or to.endswith(".exception") or any(k.arg == "exc_info" for k in call.keywords):
                    found.append(to)
    return found


SHARED = {"utils/model_lifecycle.py", "utils/dicom_pixels.py", "utils/resource_config.py"}


@pytest.mark.parametrize("path", ["logic.py", "main.py", *sorted(f"utils/{p.name}" for p in (ROOT / "utils").glob("*.py"))])
def test_no_log_line_formats_a_dataset_a_request_or_an_exception(path):
    assert logged_private_names((ROOT / path).read_text(encoding="utf-8")) == []


@pytest.mark.parametrize("line, found", [
    ("print(f'x {dicom}')", ["dicom"]), ("print(request.seriesInstanceMetadata)", ["request.seriesInstanceMetadata", "request"]),
    ("logger.info('%s', dicom.SeriesInstanceUID)", ["dicom"]), ("print(f'{e!r}')", ["e"]), ("print(str(e))", ["e"]),
    ("traceback.print_exc()", ["traceback.print_exc"]), ("logger.error('x', exc_info=True)", ["logger.error"]),
    ("print(f'{len(dicoms)} runs, {error_kind(e)}')", []), ("print(f'shape {video.shape}')", [])])
def test_the_guard_sees_what_it_must(line, found):
    assert logged_private_names(line) == found


def test_the_warnings_of_pydicom_do_not_reach_the_log():
    """pydicom quotes a malformed value in its warnings. In a process of its own: pytest resets the warning filters."""
    code = ("import sys, base64; from io import BytesIO; import logic, pydicom, warnings\n"
            "ds = pydicom.dcmread(BytesIO(base64.b64decode(sys.stdin.read())))\n"
            "[str(e.value) for e in ds]\n"
            "print('read', getattr(ds, 'Rows', None)); warnings.warn('another library')")
    odd = run_dicom()  # the same length, no longer a UID, a date or a known character set
    for good, bad in ((f"1.2.{DIGITS}.2", f"{SECRET}.2"), ("98765432", SECRET)):
        assert odd.count(good.encode()) >= 1
        odd = odd.replace(good.encode(), bad.encode().ljust(len(good), b" ")[:len(good)])
    done = subprocess.run([sys.executable, "-c", code], input=base64.b64encode(odd).decode(), capture_output=True, text=True, cwd=ROOT,
                          env={**os.environ, "PYTHONPATH": os.pathsep.join([str(ROOT), os.environ.get("PYTHONPATH", "")])})
    assert done.returncode == 0 and "read 16" in done.stdout, done.stderr
    assert "another library" in done.stderr  # only pydicom is silenced
    assert_private(done.stdout + done.stderr)


def test_an_error_is_named_without_its_text():
    try:
        leak()
    except ValueError as e:
        assert re.fullmatch(r"ValueError \(test_private_logs\.py:\d+\)", error_kind(e))
    assert error_kind(KeyError(SECRET)) == "KeyError"


def test_the_offline_predictions_print_no_study_uid(logged, monkeypatch, tmp_path):
    """integrated_study.py is run by hand on real studies."""
    torch = pytest.importorskip("torch")
    monkeypatch.syspath_prepend(str(ROOT / "models" / "deepcoro_model"))
    study = pytest.importorskip("integrated_study")
    from types import SimpleNamespace
    sample = {"uid": f"1.2.{DIGITS}.1", "clips": [None], "video_provenance": [{"path": f"/data/{SECRET}/1.avi"}]}
    result = {"severity": torch.zeros(1), "binary_probability": torch.zeros(1), "encoder_passes": 1, "measured_encoder_calls": 1,
              "crop_specs": []}
    monkeypatch.setattr(study, "StudyClips", lambda *args, **kwargs: None)
    monkeypatch.setattr(study, "DataLoader", lambda *args, **kwargs: [sample])
    monkeypatch.setattr(study, "measured_forward", lambda *args: result)
    monkeypatch.setattr(study, "study_mask_image", lambda *args: None)
    table, audit, _ = study.predictions(SimpleNamespace(eval=lambda: None, groups=["mid_rca"]), [0],
                                        SimpleNamespace(max_views=1, workers=0, out=str(tmp_path)))
    assert list(table.index) == list(audit.StudyInstanceUID) == [sample["uid"]]  # the files keep it
    text = logged()
    assert "predict 1/1: " in text and "encoder_passes" in text
    assert_private(text)
