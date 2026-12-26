"""What DeepCoro_CLIP generic writes to its log and answers on an error: the shared tests of private_log_suite.py, and the paths of this model."""
from __future__ import annotations

import sys
from pathlib import Path

MODEL = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(MODEL), str(next(p for p in MODEL.parents if p.name == "inference-models") / "tests")]

from private_log_suite import *  # noqa: E402, F401, F403  (its tests and fixtures)


KEEP = {"main_structure": "Left Coronary", "contrast_agent": "yes", "stent_presence": "absent"}


class Filter:
    """In place of the VasoVision run filter: every run is one to keep, or none is."""
    def __init__(self, keep=True):
        self.labels = KEEP if keep else {**KEEP, "contrast_agent": "no"}

    def classify(self, dicoms):
        return [dict(self.labels) for _ in dicoms]


class Network:
    """In place of the weights: the same outputs for every video."""
    def eval(self):
        return self

    def __call__(self, videos, video_mask=None):
        import torch
        return {k: torch.tensor(-9.0) for k in CustomPredictionService.read_class_mapping()}


@pytest.fixture
def service(monkeypatch):
    """The real predict, from the request to the answer, without weights or GPU."""
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: CustomPredictionService.read_class_mapping())
    monkeypatch.setattr(CustomPredictionService, "model_config", {"VideoMILWrapper": {"num_videos": 10}, "VideoEncoder": {"num_frames": 16}}, raising=False)
    monkeypatch.setattr(CustomPredictionService, "models", {"video_mil_wrapper": Network(), "run_filter": Filter()}, raising=False)
    monkeypatch.setattr("torch.cuda.is_available", lambda: False)
    return monkeypatch


@BOTH_MODES
def test_a_prediction(client, service, logged, mode):
    answer = predict(client, run_dicom(), run_dicom(), mode=mode)
    assert answer.status_code == 200 and answer.json()["success"], answer.text
    text = logged()
    assert "run 1 of 2" in text and "kept 2 of 2 runs" in text
    assert_private(text)


@BOTH_MODES
def test_runs_dropped_by_the_filter(client, service, logged, mode):
    CustomPredictionService.models["run_filter"] = Filter(keep=False)
    assert predict(client, run_dicom(), mode=mode).status_code == 200
    text = logged()
    assert "drop" in text and "kept 0 of 1 runs" in text
    assert_private(text)


@BOTH_MODES
@pytest.mark.parametrize("file, said", [
    ("not base64 " + SECRET, "Skipped an instance: invalid base64 string"),
    (f"{SECRET}^Name".encode() * 20, "Skipped an instance: invalid DICOM data"),
    (b"\0" * 128 + b"DICM" + f"{SECRET}^Name 1.2.{DIGITS}.2".encode() * 9, "exceeds the angiogram decode limits"),
    (run_dicom(PhotometricInterpretation=f"{SECRET} 1"), "Error processing a DICOM: "),
    (run_dicom(PhotometricInterpretation="PALETTE COLOR"), "Unsupported Photometric Interpretation"),
    (run_dicom(PhotometricInterpretation=None), "Error processing a DICOM: "),
    (run_dicom(Rows=4000), "exceeds the angiogram decode limits"),
    (run_dicom(PixelData=b"\1\2" * 9), "Error processing a DICOM: "),
    (run_dicom(NumberOfFrames=1, PixelData=bytes(256)), "shape is not 3D"),
    (run_dicom(NumberOfFrames=None), "shape is not 3D")],
    ids=["not-base64", "not-dicom", "malformed", "photometric", "palette", "no-photometric", "too-large", "short-pixels", "one-frame", "no-frames"])
def test_an_instance_that_cannot_be_read(client, service, logged, file, said, mode):
    answer = predict(client, file, mode=mode)
    assert answer.status_code == 200, answer.text
    text = logged()
    assert said in text, text
    assert_private(text)


@BOTH_MODES
@pytest.mark.parametrize("shape, said", [((4, 15, 16), "the DICOM height does not match"), ((4, 16, 15), "the DICOM width does not match"),
                                         ((4, 16, 16, 3), "shape is not 3D")])
def test_a_video_of_another_shape(client, service, logged, shape, said, mode):
    service.setattr(logic, "decode_pixel_array", lambda dicom, *a: np.zeros(shape, np.uint8))
    assert predict(client, run_dicom(), mode=mode).status_code == 200
    text = logged()
    assert said in text
    assert_private(text)


@BOTH_MODES
@pytest.mark.parametrize("where, said", [
    ("read_dicom", "Skipped an instance: ValueError (private_log_suite.py:"), ("decode_pixel_array", "Error processing a DICOM: ValueError"),
    ("to_display_uint8", "Error processing a DICOM: ValueError"), ("process_dicom_video", "Error processing a DICOM: ValueError")])
def test_an_error_that_quotes_a_value(client, service, logged, where, said, mode):
    service.setattr(logic, where, leak)
    assert predict(client, run_dicom(), mode=mode).status_code == 200
    text = logged()
    assert said in text, text
    assert_private(text)


@pytest.mark.parametrize("mode, where, said, status", [
    ("JSON", "process_dicom_to_video", "Error in process_dicom_to_video for kept run 1 of 1: ValueError", 200),
    ("HTML", "process_dicom_to_video", "Error in process_dicom_to_video for kept run 1 of 1: ValueError", 200),
    ("JSON", "_get_diagnosis", "Error processing JSON output: ValueError", 500),
    ("JSON", "_get_recommendations", "Error processing JSON output: ValueError", 500),
    ("JSON", "_process_predictions", "Error processing JSON output: ValueError", 500),
    ("HTML", "_process_predictions", "Error processing HTML output: ValueError", 500),
    ("JSON", "_get_dataset_normalization_stats", "Inference failed: ValueError", 500),
    ("HTML", "_get_dataset_normalization_stats", "Inference failed: ValueError", 500),
    ("HTML", "_render_html", "Error processing HTML output: ValueError", 500)])
def test_an_error_of_a_step_that_quotes_a_value(client, service, logged, where, said, status, mode):
    service.setattr(CustomPredictionService, where, leak)
    answer = predict(client, run_dicom(), mode=mode)
    assert answer.status_code == status and answer.json()["success"] is (status == 200)
    assert status == 200 or answer.json()["errorCode"] == "PROCESSING_ERROR"  # never a result with an error in place of its text
    text = logged()
    assert said in text, text
    assert_private(text)


def test_an_error_while_a_stored_result_is_drawn(client, logged, monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "report_html", leak)
    answer = client.post("/inference/render-report", json={"result": {"diagnosis": SECRET}})
    assert answer.status_code == 422
    text = logged()
    assert "render-report failed: ValueError" in text
    assert_private(text)


@pytest.fixture
def load_step():
    return CustomPredictionService, "read_class_mapping"


def changed(result: dict, path: tuple, value) -> dict:
    """The result with one value set, or a key added, at `path`."""
    result = json.loads(json.dumps(result))
    at = result
    for key in path[:-1]:
        at = at[key]
    at[path[-1]] = value
    return result


@pytest.mark.parametrize("path, value, said", [
    ((SECRET,), 1, "result: missing [], unexpected 1 key(s)"),
    (("predictions", SECRET), {}, "predictions: missing [], unexpected 1 key(s)"),
    (("predictions", "Mid LAD"), SECRET, "predictions.Mid LAD: must be an object"),
    (("predictions", "Mid LAD", SECRET), SECRET, "predictions.Mid LAD: missing [], unexpected 1 key(s)"),
    (("predictions", "Mid LAD", "regression"), SECRET, "predictions.Mid LAD.regression: must be a number"),
    (("predictions", "Mid LAD", "regression"), int(DIGITS), "predictions.Mid LAD.regression: must be within [0, 100]"),
    (("predictions", "Mid LAD", "stenosis_prob"), [SECRET], "predictions.Mid LAD.stenosis_prob: must be a number"),
    (("predictions", "Mid LAD", "diagnosis_stenosis"), SECRET, "predictions.Mid LAD.diagnosis_stenosis: does not agree"),
    (("diagnosis",), SECRET, "diagnosis: is not the text"), (("modelRecommendations", "en"), SECRET, "modelRecommendations: is not the text"),
    (("modelRecommendations", SECRET), SECRET, "modelRecommendations: is not the text"),
    (("final_reading", "rules"), SECRET, "final_reading: is not what this model writes"),
    (("final_reading",), SECRET, "final_reading: is not what this model writes")])
def test_a_stored_result_that_is_refused_is_not_repeated(client, service, logged, path, value, said):
    """A result this model wrote, with one value of another kind: each check of the report is reached."""
    result = predict(client, run_dicom()).json()["data"]
    assert client.post("/inference/render-report", json={"result": result}).status_code == 200
    answer = client.post("/inference/render-report", json={"result": changed(result, path, value)})
    assert answer.status_code == 422 and answer.json()["errorCode"] == "INVALID_RESULT"
    assert said in answer.json()["message"]
    assert_private(logged() + answer.text)


@pytest.mark.parametrize("raw", [f'{{"result": {SECRET}', '{"result": NaN}', "[" * 60000, "\xff"], ids=["cut", "nan", "deep", "latin"])
def test_a_report_body_that_is_not_json(client, logged, raw):
    answer = client.post("/inference/render-report", content=raw.encode("latin-1"))
    assert answer.status_code == 422
    assert_private(logged() + answer.text)
