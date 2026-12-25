"""What CardioSyntax writes to its log and answers on an error: the shared tests of private_log_suite.py, and the paths of this model."""
from __future__ import annotations

import sys
from pathlib import Path

MODEL = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(MODEL), str(next(p for p in MODEL.parents if p.name == "inference-models") / "tests")]

from private_log_suite import *  # noqa: E402, F401, F403  (its tests and fixtures)


CLASS_MAPPING = json.loads((ROOT / "models/class_mapping.json").read_text(encoding="utf-8"))


class Network:
    """In place of the weights: the same outputs for every video."""
    def eval(self):
        return self

    def __call__(self, videos, video_mask=None):
        import torch
        return {k: torch.tensor([[12.34]]) for k in CLASS_MAPPING}


@pytest.fixture
def service(monkeypatch):
    """The real predict, from the request to the answer, without weights or GPU."""
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    monkeypatch.setattr(CustomPredictionService, "_class_mapping", CLASS_MAPPING, raising=False)
    monkeypatch.setattr(CustomPredictionService, "model_config", {"VideoMILWrapper": {"num_videos": 10, "frame_stride": 1}, "VideoEncoder": {"num_frames": 16}}, raising=False)
    monkeypatch.setattr(CustomPredictionService, "models", {"video_mil_wrapper": Network()}, raising=False)
    monkeypatch.setattr("torch.cuda.is_available", lambda: False)
    return monkeypatch


@BOTH_MODES
def test_a_prediction(client, service, logged, mode):
    answer = predict(client, run_dicom(), run_dicom(), mode=mode)
    assert answer.status_code == 200 and answer.json()["success"], answer.text
    text = logged()
    assert_private(text)


@BOTH_MODES
@pytest.mark.parametrize("file, said", [
    ("not base64 " + SECRET, "Skipped an instance: invalid base64 string"),
    (f"{SECRET}^Name".encode() * 20, "Skipped an instance: invalid DICOM data"),
    (b"\0" * 128 + b"DICM" + f"{SECRET}^Name 1.2.{DIGITS}.2".encode() * 9, "Error processing a DICOM: "),
    (run_dicom(PhotometricInterpretation=f"{SECRET} 1"), "Error processing a DICOM: "),
    (run_dicom(PhotometricInterpretation="PALETTE COLOR"), "Unsupported Photometric Interpretation"),
    (run_dicom(PhotometricInterpretation=None), "Error processing a DICOM: "),
    (run_dicom(Rows=4000), "Error processing a DICOM: "),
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
    ("_read_dicom", "Skipped an instance: ValueError (private_log_suite.py:"), ("decode_pixel_array", "Error processing a DICOM: ValueError"),
    ("to_display_uint8", "Error processing a DICOM: ValueError"), ("process_dicom_video", "Error processing a DICOM: ValueError")])
def test_an_error_that_quotes_a_value(client, service, logged, where, said, mode):
    service.setattr(logic, where, leak)
    assert predict(client, run_dicom(), mode=mode).status_code == 200
    text = logged()
    assert said in text, text
    assert_private(text)


@BOTH_MODES
@pytest.mark.parametrize("where, said, status", [
    ("process_dicom_to_video", "Error in process_dicom_to_video for run 1 of 1: ValueError", 200),
    ("_get_diagnosis", "Error in _get_diagnosis: ValueError", 200), ("_get_recommendations", "Error in _get_recommendations: ValueError", 200),
    ("_get_dataset_normalization_stats", "Inference failed: ValueError", 200),
    ("_process_predictions", "Error in _process_predictions: ValueError", 200)])
def test_an_error_of_a_step_that_quotes_a_value(client, service, logged, where, said, status, mode):
    service.setattr(CustomPredictionService, where, leak)
    assert predict(client, run_dicom(), mode=mode).status_code == status
    text = logged()
    assert said in text, text
    assert_private(text)


@pytest.fixture
def load_step():
    return logic.json, "load"
