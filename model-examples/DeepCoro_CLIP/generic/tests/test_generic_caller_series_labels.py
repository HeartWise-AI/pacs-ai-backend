"""Caller view labels must not replace the server run filter."""

import asyncio
import base64
import json
import sys
from pathlib import Path

import pydicom
import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import logic
from logic import NO_DIAGNOSTIC_RUN_EN, CustomPredictionService
from utils.http_utils import PredictRequest

LEFT = "1.2.840.113619.2.55.1"
RIGHT = "1.2.840.113619.2.55.2"
BOTH = [LEFT, RIGHT]


class _KeepCoronaryRuns:
    def classify(self, dicoms):
        rows = []
        for index, _dicom in enumerate(dicoms):
            rows.append(
                {
                    "main_structure": "Left Coronary" if index % 2 == 0 else "Right Coronary",
                    "contrast_agent": "yes",
                    "stent_presence": "absent",
                }
            )
        return rows


def _series():
    rows = []
    for uid in BOTH:
        item = pydicom.Dataset()
        item.SeriesInstanceUID = uid
        item.SeriesTime = "090000"
        rows.append(item)
    return rows


def _service():
    service = CustomPredictionService.__new__(CustomPredictionService)
    service.models = {"run_filter": _KeepCoronaryRuns()}
    return service


def _request(metadata):
    return PredictRequest(
        seriesInstanceImages={1: {1: "eA=="}, 2: {1: "eA=="}},
        additionalMetadata=metadata,
        outputMode="JSON",
    )


def _install(monkeypatch, service):
    pending = iter(_series())

    def read(_stream):
        return next(pending)

    monkeypatch.setattr(logic.pydicom, "dcmread", read)
    monkeypatch.setattr(service, "_is_valid_base64", lambda value: True)
    monkeypatch.setattr(service, "_is_valid_dicom", lambda value: True)
    seen = []

    def run(dicoms):
        seen.append([str(item.SeriesInstanceUID) for item in dicoms])
        if {str(item.SeriesInstanceUID) for item in dicoms} != set(BOTH):
            return None
        return {"kept": 1}

    monkeypatch.setattr(service, "_run_inference", run)
    monkeypatch.setattr(service, "_process_predictions", lambda probability: {"kept": True})
    monkeypatch.setattr(service, "_get_diagnosis", lambda predictions: "scored from both runs")
    monkeypatch.setattr(service, "_get_recommendations", lambda predictions, language="en": "scored")
    monkeypatch.setattr(logic.HTMLParser, "generate_detection_results", lambda data: data["diagnosis"])
    return seen


@pytest.mark.parametrize(
    "metadata",
    [
        {"note": "present"},
        {LEFT: {"status": "diagnostic", "main_structure": "Left Coronary"}},
    ],
)
@pytest.mark.parametrize("handler", ["_handle_json_output", "_handle_html_output"])
def test_caller_series_labels_do_not_replace_the_run_filter(monkeypatch, metadata, handler):
    manifest = json.loads((ROOT / "data/model_info.json").read_text())
    assert manifest["supportedAdditionalMetadata"] == []
    service = _service()
    seen = _install(monkeypatch, service)
    result = asyncio.run(getattr(service, handler)(_request(metadata)))

    assert seen == [BOTH] or (len(seen) == 1 and set(seen[0]) == set(BOTH) and len(seen[0]) == 2)
    if handler == "_handle_json_output":
        assert result["diagnosis"] != NO_DIAGNOSTIC_RUN_EN
        assert result["predictions"] == {"kept": True}
    else:
        page = base64.b64decode(result["htmlBase64"]).decode()
        assert NO_DIAGNOSTIC_RUN_EN not in page
        assert "scored from both runs" in page
