"""Caller diagnostic labels must not change which submitted runs DeepCORO-SYNTAX scores.

data/model_info.json lists no supported additional metadata. Both the HTML and JSON
handlers still replace the submitted series with the caller's diagnostic coronary
subset before inference. These tests fail while that filter is applied, and pass
once every submitted series is scored. The default registration output mode is JSON,
so the JSON handler is the path a predict call uses unless an operator registered HTML.
"""

import asyncio
import base64
import json
import sys
from io import BytesIO
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

pytest.importorskip("pydicom")
torch = pytest.importorskip("torch")

from pydicom.dataset import Dataset, FileMetaDataset  # noqa: E402
from pydicom.uid import ExplicitVRLittleEndian, SecondaryCaptureImageStorage  # noqa: E402

from logic import CustomPredictionService  # noqa: E402
from utils.http_utils import PredictRequest  # noqa: E402

MILD_SERIES = "1.2.840.113619.2.55.3.604865185.1"
SEVERE_SERIES = "1.2.840.113619.2.55.3.604865185.2"
BOTH_SERIES = (MILD_SERIES, SEVERE_SERIES)
HEART_TEAM = "refer to the Heart Team"
RULE_OUT = "rule-out: negative predictive value"


def _dicom_base64(series_uid: str) -> str:
    meta = FileMetaDataset()
    meta.MediaStorageSOPClassUID = SecondaryCaptureImageStorage
    meta.MediaStorageSOPInstanceUID = series_uid + ".1"
    meta.TransferSyntaxUID = ExplicitVRLittleEndian
    dataset = Dataset()
    dataset.file_meta = meta
    dataset.preamble = b"\0" * 128
    dataset.SOPClassUID = meta.MediaStorageSOPClassUID
    dataset.SOPInstanceUID = meta.MediaStorageSOPInstanceUID
    dataset.SeriesInstanceUID = series_uid
    buffer = BytesIO()
    dataset.save_as(buffer, implicit_vr=False, little_endian=True, enforce_file_format=True)
    return base64.b64encode(buffer.getvalue()).decode("ascii")


def _request(output_mode: str, metadata: dict | None) -> PredictRequest:
    # JSON object shape of dockerinference.Predict: int map keys are strings.
    payload = {
        "seriesInstanceImages": {
            "1": {"1": _dicom_base64(SEVERE_SERIES)},
            "2": {"1": _dicom_base64(MILD_SERIES)},
        },
        "outputMode": output_mode,
    }
    if metadata is not None:
        payload["additionalMetadata"] = metadata
    return PredictRequest.model_validate(payload)


def _install_scoring(prediction, monkeypatch):
    """The network scores only the runs it is given. See the CardioSyntax twin of this test."""
    scored_calls = []

    def run(dicoms):
        scored = tuple(str(dicom.SeriesInstanceUID) for dicom in dicoms)
        scored_calls.append(scored)
        if set(scored) == set(BOTH_SERIES):
            value = 40.0
        elif set(scored) == {MILD_SERIES}:
            value = 1.0
        else:
            raise AssertionError(f"inference saw unexpected series {scored}")
        zeros = torch.zeros(1)
        return {
            "syntax": torch.tensor([[value]]),
            "syntax_left": torch.tensor([[value]]),
            "syntax_right": torch.tensor([[value]]),
            "syntax_category": torch.stack([zeros + 1, zeros, zeros, zeros], dim=-1),
            "syntax_left_category": torch.stack([zeros + 1, zeros, zeros, zeros], dim=-1),
            "syntax_right_category": torch.stack([zeros + 1, zeros, zeros], dim=-1),
        }

    monkeypatch.setattr(prediction, "_run_inference", run)
    return scored_calls


@pytest.fixture
def service(monkeypatch):
    monkeypatch.chdir(ROOT)
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True, raising=False)
    monkeypatch.setattr(CustomPredictionService, "supported_output_modes", [], raising=False)
    monkeypatch.setattr(CustomPredictionService, "model_info", {}, raising=False)
    monkeypatch.setattr(
        CustomPredictionService,
        "_class_mapping",
        json.loads((ROOT / "models/class_mapping.json").read_text(encoding="utf-8")),
        raising=False,
    )
    prediction = CustomPredictionService.__new__(CustomPredictionService)
    prediction.scored_calls = _install_scoring(prediction, monkeypatch)
    return prediction


def _report_text(service, output_mode: str, metadata):
    success, response = asyncio.run(service.predict(_request(output_mode, metadata)))
    assert success, response
    if output_mode == "HTML":
        text = base64.b64decode(response["htmlBase64"]).decode("utf-8")
    else:
        text = response["modelRecommendations"]["en"]
    scored = service.scored_calls[-1]
    assert set(scored) == set(BOTH_SERIES), (scored, text)
    return text


def test_unlabeled_submission_scores_every_series(service):
    for output_mode in ("HTML", "JSON"):
        text = _report_text(service, output_mode, None)
        assert HEART_TEAM in text
        assert RULE_OUT not in text


@pytest.mark.parametrize("output_mode", ["HTML", "JSON"])
def test_caller_diagnostic_label_cannot_drop_submitted_series(service, output_mode):
    text = _report_text(
        service,
        output_mode,
        {MILD_SERIES: {"main_structure": "Left Coronary", "status": "diagnostic"}},
    )
    assert HEART_TEAM in text
    assert RULE_OUT not in text
