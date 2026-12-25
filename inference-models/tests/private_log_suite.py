"""The privacy tests shared by the services that use utils/private_log.py: DeepCORO-JEPA, DeepCoro_CLIP generic and CardioSyntax.

What a service writes to its log and answers on an error never holds a patient, a study or a part of the request: only counts,
technical facts and error types. The data are invented; every identifying value holds the marker SENTINEL or 98765, and everything
written to stdout, stderr and the log records, and every answer, is searched for them.

tests/test_private_logs.py of a model imports everything here (`from private_log_suite import *`), gives the fixtures `service` (the
real predict without weights) and `load_step` (what load_model calls, as arguments of monkeypatch.setattr), and adds the paths of its
own. The tests run in the image of the model.
"""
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
import time
from http.client import HTTPConnection
from io import BytesIO
from pathlib import Path

import numpy as np
import pydicom
import pytest
from fastapi.testclient import TestClient
from pydicom.dataset import FileDataset, FileMetaDataset
from pydicom.uid import ExplicitVRLittleEndian

import logic
from logic import CustomPredictionService
from utils.private_log import error_kind

ROOT = Path(logic.__file__).resolve().parent  # of the model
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


def predict(client, *files, mode="JSON"):
    return client.post("/inference/predict", json=body(*files, mode=mode))


def assert_private(text: str) -> None:
    assert SECRET not in text and DIGITS not in text, text


def leak(*args, **kwargs):
    raise ValueError(f"cannot read {SECRET}^Name of 1.2.{DIGITS}.2")


BOTH_MODES = pytest.mark.parametrize("mode", ["JSON", "HTML"])


@pytest.fixture
def logged(capfd, caplog):
    """Everything written so far to stdout, stderr and the log records."""
    caplog.set_level(logging.DEBUG)

    def read() -> str:
        out, err = capfd.readouterr()
        return "\n".join([out, err, caplog.text])
    return read


@pytest.fixture(scope="module")
def client():
    cwd = os.getcwd()
    os.chdir(ROOT)  # main.py reads config.json, data/ and docs/ from the working directory
    try:
        import main
    finally:
        os.chdir(cwd)
    return TestClient(main.app)  # no `with`: the startup idle watcher is not started


# -- the answers on an error ------------------------------------------------------------------------------------------------------

@BOTH_MODES
def test_an_error_of_the_prediction_is_answered_without_its_text(client, service, logged, mode):
    service.setattr(CustomPredictionService, f"_handle_{mode.lower()}_output", leak)
    answer = predict(client, run_dicom(), mode=mode)
    assert answer.status_code == 500
    assert (answer.json()["errorCode"], answer.json()["message"]) == ("PROCESSING_ERROR", f"Error processing {mode} output: ValueError")
    text = logged()
    assert f"Error processing {mode} output: ValueError (private_log_suite.py:" in text
    assert_private(text + answer.text)


@BOTH_MODES
def test_an_attribute_error_of_the_prediction_is_not_a_missing_handler(client, service, logged, mode):
    async def handler(self, request):
        return getattr(object(), SECRET)
    service.setattr(CustomPredictionService, f"_handle_{mode.lower()}_output", handler)
    answer = predict(client, run_dicom(), mode=mode)
    assert (answer.status_code, answer.json()["errorCode"]) == (500, "PROCESSING_ERROR"), answer.text
    assert_private(logged() + answer.text)


def test_a_mode_without_a_handler_is_not_implemented(client, service, logged):
    service.setattr(CustomPredictionService, "supported_output_modes", ["JSON", "OTHER"])
    answer = predict(client, run_dicom(), mode="OTHER")
    assert (answer.status_code, answer.json()["errorCode"]) == (501, "HANDLER_METHOD_NOT_FOUND")
    assert_private(logged() + answer.text)


def test_an_answer_that_cannot_be_written_is_an_error_without_its_text(client, service, logged):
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


@BOTH_MODES
@pytest.mark.parametrize("images", [None, {}, {f"{DIGITS}1": {}}], ids=["null", "none", "empty-series"])
def test_a_request_without_an_image(client, service, logged, images, mode):
    """HTML mode answered 500 for null; it answers the page of a study without a readable run."""
    answer = client.post("/inference/predict", json={**body(mode=mode), "seriesInstanceImages": images})
    assert answer.status_code == 200, answer.text
    assert_private(logged() + answer.text)


@BOTH_MODES
@pytest.mark.parametrize("bad", ["not base64 " + SECRET, f"{SECRET}^Name".encode() * 20,
                                 b"\0" * 128 + b"DICM" + f"{SECRET}^Name 1.2.{DIGITS}.2".encode() * 9], ids=["not-base64", "not-dicom", "malformed"])
def test_an_unreadable_instance_next_to_a_good_one_is_skipped(client, service, logged, bad, mode):
    """In both modes the good run reaches the network: HTML mode answered 500 for one unreadable instance."""
    seen = []
    real = CustomPredictionService._run_inference
    service.setattr(CustomPredictionService, "_run_inference",
                    lambda self, dicoms, *a, **k: seen.append(sum("PixelData" in d for d in dicoms)) or real(self, dicoms, *a, **k))
    answer = predict(client, bad, run_dicom(), mode=mode)
    assert seen == [1], answer.text
    assert_private(logged() + (answer.text if answer.status_code != 200 else ""))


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


def test_a_model_that_cannot_be_loaded_or_stopped(client, logged, monkeypatch, load_step):
    """The text of the error reaches neither the log, nor the answer of predict, nor those of utils/model_lifecycle.py."""
    import main
    monkeypatch.setattr(CustomPredictionService, "is_initialized", False)
    monkeypatch.chdir(ROOT)
    monkeypatch.setattr(*load_step, leak)
    answer = predict(client, run_dicom())
    assert answer.status_code == 500
    assert (answer.json()["errorCode"], answer.json()["message"]) == ("MODEL_ERROR", "The model could not be loaded")
    with pytest.raises(Exception) as failed:
        asyncio.run(main.model_lifecycle.load())
    assert str(failed.value) == "Failed to load model: ValueError"
    state = json.dumps(asyncio.run(main.model_lifecycle.runtime()))
    text = logged()
    assert "load_model failed: ValueError (private_log_suite.py:" in text
    assert_private(text + answer.text + state)


def test_load_and_stop_give_no_error_text():
    tree = ast.parse((ROOT / "logic.py").read_text(encoding="utf-8"))
    functions = [f for f in ast.walk(tree) if isinstance(f, ast.FunctionDef) and f.name in ("load_model", "stop_model")]
    assert functions and all("without_error_text" in map(ast.unparse, f.decorator_list) for f in functions)


# -- the whole process ------------------------------------------------------------------------------------------------------------

# The served app with routes that fail outside every try/except of main.py. Run by uvicorn, as in the container.
SERVER = r'''
import asyncio, logging, sys, types, warnings
import main, uvicorn
from fastapi import Depends
from starlette.responses import StreamingResponse
TEXT = sys.argv[2]
def leak(): raise ValueError(TEXT)
app = main.app
@app.get("/t/route")
async def route(): leak()
@app.get("/t/dependency")
async def dependency(x=Depends(leak)): pass
@app.get("/t/stream")
async def stream():
    async def parts():
        yield b"part"
        leak()
    return StreamingResponse(parts())
@app.get("/t/task")
async def task():
    async def failing(): leak()
    asyncio.create_task(failing()); await asyncio.sleep(.05)
    import gc; gc.collect()
@app.get("/t/thread")
def thread():
    import threading
    t = threading.Thread(target=leak); t.start(); t.join()
@app.get("/t/warning")
def warning():
    # attributed to the caller, as pydicom does (stacklevel 2), and from another decoder
    def helper(): warnings.warn(TEXT, stacklevel=2)
    helper()
    for name in ("pydicom.filereader", "PIL.Image", "openjpeg.utils", "numpy.lib.x"):
        module = types.ModuleType(name)
        exec(compile("import warnings, logging\n"
                     "def warn(text):\n    warnings.warn(text); warnings.warn(text, UserWarning, stacklevel=2); warnings.warn(text, RuntimeWarning, stacklevel=3)\n"
                     "def log(text):\n    logger = logging.getLogger(__name__); logger.error('value %s', text); logger.warning(text)\n"
                     "    try:\n        raise KeyError(text)\n    except KeyError:\n        logger.exception('failed')\n"
                     "    logging.getLogger('uvicorn.error').error('failed', exc_info=ValueError(text))\n"
                     "    logger.error('%d', text)\n",
                     "/site-packages/" + name.replace(".", "/") + ".py", "exec"), module.__dict__)
        module.warn(TEXT); module.log(TEXT)
    logging.captureWarnings(True); warnings.warn(TEXT + "again"); logging.captureWarnings(False)
@app.middleware("http")
async def middleware(request, call_next):
    if request.url.path == "/t/middleware": leak()
    return await call_next(request)
uvicorn.run(app, host="127.0.0.1", port=int(sys.argv[1]))
'''


@pytest.fixture(scope="module")
def server(tmp_path_factory):
    """`ask(method, path, body)` of the served app in a process of its own, and `log()`, what the process wrote once it is stopped."""
    out = tmp_path_factory.mktemp("server") / "log"
    port = 18765
    with open(out, "wb") as f:
        process = subprocess.Popen([sys.executable, "-c", SERVER, str(port), f"cannot read {SECRET}^Name of 1.2.{DIGITS}.2"], cwd=ROOT, stdout=f, stderr=f,
                                   env={**os.environ, "PYTHONUNBUFFERED": "1", "PYTHONPATH": os.pathsep.join([str(ROOT), os.environ.get("PYTHONPATH", "")])})

        def ask(method, path, sent=None):
            connection = HTTPConnection("127.0.0.1", port, timeout=20)
            try:
                connection.request(method, path, sent, {"content-type": "application/json"} if sent else {})
                answer = connection.getresponse()
                return answer.status, answer.read().decode("utf-8", "replace")
            finally:
                connection.close()

        def log():
            process.terminate()
            process.wait(20)
            return out.read_text(encoding="utf-8", errors="replace")
        try:
            for _ in range(300):
                try:
                    ask("GET", "/inference/model-info")
                    break
                except OSError:
                    assert process.poll() is None, out.read_text()
                    time.sleep(.2)
            yield ask, log
        finally:
            process.kill()


def test_the_served_process_writes_and_answers_no_value(server):
    """Errors raised in a route, a dependency, a middleware, a background task and a thread; warnings with any stacklevel and from any
    module; records of any logger; the access log. Under uvicorn, whose own loggers would print the error with its text."""
    ask, log = server
    for where in ("route", "dependency", "middleware"):
        status, answer = ask("GET", f"/t/{where}?study=1.2.{DIGITS}.1&name={SECRET}")
        assert status == 500, answer
        assert json.loads(answer) == {"success": False, "message": "Error processing the request: ValueError", "errorCode": "PROCESSING_ERROR",
                                      "data": {}}, answer
    for where in ("task", "thread", "warning"):
        assert ask("GET", f"/t/{where}")[0] == 200
    with pytest.raises(Exception):
        ask("GET", "/t/stream")  # the answer had begun: the connection is cut
    assert ask("POST", f"/inference/render-report?language={SECRET}", b"{}")[0] in (404, 422)
    assert ask("GET", f"/inference/model-info?study=1.2.{DIGITS}.1")[0] == 200
    text = log()
    assert_private(text)
    assert "Traceback" not in text
    for said in ("Unhandled error: ValueError (<string>:", "Warning: UserWarning (", "Warning: RuntimeWarning (", "Image.py:",
                 '"GET /inference/model-info HTTP/1.1" 200', "Exception in ASGI application"):
        assert said in text, (said, text)


def test_the_warnings_of_pydicom_do_not_reach_the_log():
    """pydicom quotes a malformed value in its warnings. In a process of its own: pytest resets the warning filters."""
    code = ("import sys, base64; from io import BytesIO; import logic, pydicom, warnings\n"
            "ds = pydicom.dcmread(BytesIO(base64.b64decode(sys.stdin.read())))\n"
            "[str(e.value) for e in ds]\n"
            "print('read', getattr(ds, 'Rows', None))")
    odd = run_dicom()  # the same length, no longer a UID, a date or a known character set
    for good, bad in ((f"1.2.{DIGITS}.2", f"{SECRET}.2"), ("98765432", SECRET)):
        assert odd.count(good.encode()) >= 1
        odd = odd.replace(good.encode(), bad.encode().ljust(len(good), b" ")[:len(good)])
    done = subprocess.run([sys.executable, "-c", code], input=base64.b64encode(odd).decode(), capture_output=True, text=True, cwd=ROOT,
                          env={**os.environ, "PYTHONPATH": os.pathsep.join([str(ROOT), os.environ.get("PYTHONPATH", "")])})
    assert done.returncode == 0 and "read 16" in done.stdout, done.stderr
    assert_private(done.stdout + done.stderr)


def test_nginx_keeps_no_access_log():
    """Its lines hold the query string; uvicorn logs each request, without it."""
    assert re.findall(r"access_log\s+([^;]+);", (ROOT / "nginx.conf").read_text(encoding="utf-8")) == ["off"]


def test_an_error_is_named_without_its_text():
    try:
        leak()
    except ValueError as e:
        assert re.fullmatch(r"ValueError \(private_log_suite\.py:\d+\)", error_kind(e))
    assert error_kind(KeyError(SECRET)) == "KeyError"


# -- the source: every Python file of the model but its tests ---------------------------------------------------------------------

# The same file in every container. model_lifecycle.py gets errors without a text (without_error_text), the errors of dicom_pixels.py
# are printed with error_kind, and resource_config.py reads the metadata of the image, not a request.
SAME_IN_EVERY_MODEL = {"utils/model_lifecycle.py", "utils/dicom_pixels.py", "utils/resource_config.py"}
# the refusal of a stored result: its text is written by report_input.py and repeats nothing of the result
ALLOWED = {"main.py": {"ResultError"}}
# what a log line may not format: a dataset, a request, its parts; their len() or type() is fine
PRIVATE_NAMES = {"dicom", "dicoms", "ds", "dataset", "datasets", "d", "request", "payload", "body", "raw", "b64", "dicom_data", "dicom_base64",
                 "kept", "clip_dicoms", "views", "metadata", "series_number", "instance_number", "dicom_name", "name", "header", "uid", "record"}
SAFE_CALLS = {"len", "type", "error_kind", "isinstance"}


def private_uses(source: str, allowed=frozenset()) -> list[str]:
    """What the source prints or logs of PRIVATE_NAMES, and every use of a caught error, whatever its name, but error_kind(e),
    type(e), isinstance(e, ...) and `raise ... from e`."""
    tree, found = ast.parse(source), []

    def visit(node, names, attributes=False):
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id in SAFE_CALLS:
            return
        if isinstance(node, ast.Name) and node.id in names or attributes and isinstance(node, ast.Attribute) and node.attr.startswith("seriesInstance"):
            found.append(ast.unparse(node))
        for field, value in ast.iter_fields(node):
            if isinstance(node, ast.Raise) and field == "cause":
                continue
            for child in value if isinstance(value, list) else [value]:
                if isinstance(child, ast.AST):
                    visit(child, names, attributes)

    for node in ast.walk(tree):
        if isinstance(node, ast.ExceptHandler) and node.name and not (node.type is not None and ast.unparse(node.type) in allowed):
            for statement in node.body:
                visit(statement, {node.name})
        if isinstance(node, ast.Call):
            to = ast.unparse(node.func)
            if to in ("print", "pprint", "pprint.pprint", "sys.stdout.write", "sys.stderr.write", "warnings.warn") or re.match(
                    r"(logging|log|logger|_logger|traceback)\.(debug|info|warning|error|critical|exception|log|print_\w+|format_\w+)$", to):
                for argument in [*node.args, *(k.value for k in node.keywords)]:
                    visit(argument, PRIVATE_NAMES, True)
                if to.startswith("traceback.") or to.endswith(".exception") or any(k.arg == "exc_info" for k in node.keywords):
                    found.append(to)
    return found


def test_no_file_formats_an_error_a_dataset_or_a_request():
    files = [p for p in sorted(ROOT.rglob("*.py")) if p.relative_to(ROOT).parts[0] != "tests"]
    names = {p.relative_to(ROOT).as_posix() for p in files}
    assert {"logic.py", "main.py", "utils/genericLogic.py"} <= names and any(n.startswith("models/") for n in names)
    found = {n: uses for n in sorted(names - SAME_IN_EVERY_MODEL)
             if (uses := private_uses((ROOT / n).read_text(encoding="utf-8"), ALLOWED.get(n, frozenset())))}
    assert found == {}


@pytest.mark.parametrize("source, found", [
    ("print(f'x {dicom}')", ["dicom"]), ("print(request.seriesInstanceMetadata)", ["request.seriesInstanceMetadata", "request"]),
    ("logger.info('%s', dicom.SeriesInstanceUID)", ["dicom"]), ("traceback.print_exc()", ["traceback.print_exc"]),
    ("logger.error('x', exc_info=True)", ["logger.error"]), ("print(f'{len(dicoms)} runs')", []), ("print(f'shape {video.shape}')", []),
    ("try: f()\nexcept Exception as ex: print(ex)", ["ex"]), ("try: f()\nexcept Exception as oops: raise RuntimeError(f'{oops!r}')", ["oops"]),
    ("try: f()\nexcept Exception as e: x = str(e)", ["e"]), ("try: f()\nexcept Exception as e: print(e.args)", ["e"]),
    ("try: f()\nexcept Exception as e:\n    print(error_kind(e), type(e).__name__)\n    raise RuntimeError('x') from e", []),
    ("try: f()\nexcept ResultError as e: g(str(e))", ["e"])])
def test_the_guard_sees_what_it_must(source, found):
    assert private_uses(source) == found
