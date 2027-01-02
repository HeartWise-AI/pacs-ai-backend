"""What DeepCORO-JEPA writes to its log and answers on an error: the shared tests of private_log_suite.py, and the paths of this model."""
from __future__ import annotations

import sys
from pathlib import Path

MODEL = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(MODEL), str(next(p for p in MODEL.parents if p.name == "inference-models") / "tests")]

from private_log_suite import *  # noqa: E402, F401, F403  (its tests and fixtures)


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


@pytest.mark.parametrize("where, said", [("_read_dicom", "dcmread failed: ValueError (private_log_suite.py:"),
                                         ("decode_pixel_array", "dicom_to_avi error: ValueError (private_log_suite.py:")])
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


@pytest.fixture
def load_step():
    return logic.json, "load"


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


def test_a_file_opencv_cannot_open_is_not_named(tmp_path):
    """OpenCV writes to the stderr of the process, below Python."""
    (tmp_path / f"{SECRET}.avi").write_bytes(b"RIFF" + b"\0" * 99)
    code = ("import sys; sys.path.insert(0, 'models/deepcoro_model')\nimport integrated_data as d\n"
            "for path in sys.argv[1:]:\n"
            "    for read in (d.load_video_clip, lambda p: d.read_arcade({'image_path': p})):\n"
            "        try:\n            read(path)\n        except (ValueError, OSError, ImportError) as e:\n            print(type(e).__name__, e)\n")
    done = subprocess.run([sys.executable, "-c", code, str(tmp_path / f"{SECRET}.avi"), str(tmp_path / f"{SECRET}-none.avi"), str(tmp_path / f"{SECRET}_%d.png")],
                          capture_output=True, text=True, cwd=ROOT)
    assert done.returncode == 0 and "Unreadable video" in done.stdout, done.stderr
    assert_private(done.stdout + done.stderr)
