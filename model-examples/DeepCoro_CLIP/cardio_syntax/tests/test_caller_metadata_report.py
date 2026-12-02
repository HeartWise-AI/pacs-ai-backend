"""Caller diagnostic labels must not change which submitted runs CardioSyntax scores.

The catalog (data/model_info.json) lists no supported additional metadata. A signed-in
caller can still put series labels on the predict request. These tests fail while the
HTML handler drops every run that the caller does not mark diagnostic left or right
coronary, and pass once every submitted series is scored.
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

pydicom = pytest.importorskip("pydicom")
pytest.importorskip("torch")

from pydicom.dataset import Dataset, FileMetaDataset  # noqa: E402
from pydicom.uid import ExplicitVRLittleEndian, SecondaryCaptureImageStorage  # noqa: E402

from logic import CustomPredictionService  # noqa: E402
from utils.http_utils import PredictRequest  # noqa: E402

MILD_SERIES = "1.2.840.113619.2.55.3.604865185.1"
SEVERE_SERIES = "1.2.840.113619.2.55.3.604865185.2"
BOTH_SERIES = (MILD_SERIES, SEVERE_SERIES)
CABG = "Surgical revascularization (CABG) is preferred"
NO_REVASCULARIZATION = "No revascularization is indicated"


class _Score:
    """Stand-in for a 0-dim torch tensor. _process_predictions reads .item()."""

    def __init__(self, value: float):
        self._value = value

    def item(self):
        return self._value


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


def _request(metadata: dict | None) -> PredictRequest:
    # JSON object shape of dockerinference.Predict: int map keys are strings.
    payload = {
        "seriesInstanceImages": {
            "1": {"1": _dicom_base64(SEVERE_SERIES)},
            "2": {"1": _dicom_base64(MILD_SERIES)},
        },
        "outputMode": "HTML",
    }
    if metadata is not None:
        payload["additionalMetadata"] = metadata
    return PredictRequest.model_validate(payload)


def _install_scoring(prediction, monkeypatch):
    """The network scores only the runs it is given.

    Both submitted series stand in for a study whose full set is severe.
    The single series the attacker keeps stands in for a study that is not.
    Any other set is a test bug, not a model result.
    """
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
        return {head: _Score(value) for head in ("syntax", "syntax_left", "syntax_right")}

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


def _html_report(service, metadata):
    success, response = asyncio.run(service.predict(_request(metadata)))
    assert success, response
    html = base64.b64decode(response["htmlBase64"]).decode("utf-8")
    scored = service.scored_calls[-1]
    assert set(scored) == set(BOTH_SERIES), (scored, html)
    return html


def test_unlabeled_submission_scores_every_series(service):
    html = _html_report(service, None)
    assert CABG in html
    assert NO_REVASCULARIZATION not in html


def test_caller_diagnostic_label_cannot_drop_submitted_series(service):
    # The attacker marks only the milder series diagnostic and leaves the
    # severe series in the request. The report must still follow the full set.
    html = _html_report(
        service,
        {MILD_SERIES: {"main_structure": "Left Coronary", "status": "diagnostic"}},
    )
    assert CABG in html
    assert NO_REVASCULARIZATION not in html
