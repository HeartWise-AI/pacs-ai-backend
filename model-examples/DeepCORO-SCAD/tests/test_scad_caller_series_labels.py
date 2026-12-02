"""Series the server already decoded must be scored even when the caller sends view labels.

DeepCORO-SCAD declares no supported additional metadata. A non-empty additionalMetadata
object is still treated as per-series status and coronary side, and every clip that is
missing, not diagnostic, or not left or right coronary is dropped before scoring. The
JSON object that returns is the stored-result document render-report draws.
"""

import asyncio
import base64
import json
import sys
from pathlib import Path

import pydicom
import pytest
import torch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from logic import CustomPredictionService
from report_input import NO_VIDEO_HTML
from utils.http_utils import PredictRequest

LEFT = "1.2.840.113619.2.55.1"
RIGHT = "1.2.840.113619.2.55.2"
BOTH = [LEFT, RIGHT]


@pytest.fixture
def service(monkeypatch):
    monkeypatch.setattr(
        CustomPredictionService,
        "_class_mapping",
        json.loads((ROOT / "models/class_mapping.json").read_text()),
        raising=False,
    )
    monkeypatch.setattr(
        CustomPredictionService,
        "model_config",
        json.loads((ROOT / "models/config.json").read_text()),
        raising=False,
    )
    monkeypatch.setattr(CustomPredictionService, "models", {})
    monkeypatch.setattr(CustomPredictionService, "is_initialized", False)
    monkeypatch.setattr(torch.cuda, "is_available", lambda: False)
    return CustomPredictionService.__new__(CustomPredictionService)


def _series():
    rows = []
    for uid, series_time in ((LEFT, "090000"), (RIGHT, "091000")):
        item = pydicom.Dataset()
        item.SeriesInstanceUID = uid
        item.SeriesTime = series_time
        rows.append(item)
    return rows


def _outputs():
    return {
        "scad": torch.tensor([[0.0]]),
        "cad": torch.tensor([[0.0]]),
        "other": torch.tensor([[0.0]]),
        "stenosis": torch.tensor([[0.0]]),
    }


def _request(metadata):
    return PredictRequest(
        seriesInstanceImages={1: {1: "eA=="}, 2: {1: "eA=="}},
        additionalMetadata=metadata,
        outputMode="JSON",
    )


@pytest.mark.parametrize(
    "metadata",
    [
        {"note": "present"},
        {LEFT: {"status": "diagnostic", "main_structure": "Left Coronary"}},
        {
            LEFT: {"status": "non-diagnostic", "main_structure": "Left Coronary"},
            RIGHT: {"status": "diagnostic", "main_structure": "Aorta"},
        },
    ],
)
@pytest.mark.parametrize("handler", ["_handle_json_output", "_handle_html_output"])
def test_caller_series_labels_do_not_change_the_scored_runs(service, monkeypatch, metadata, handler):
    manifest = json.loads((ROOT / "data/model_info.json").read_text())
    assert manifest["supportedAdditionalMetadata"] == []

    decoded = _series()
    monkeypatch.setattr(service, "_decode_dicoms", lambda request: list(decoded))
    seen = []

    def run(dicoms, metadata=None, **kwargs):
        seen.append([str(item.SeriesInstanceUID) for item in dicoms])
        if {str(item.SeriesInstanceUID) for item in dicoms} != set(BOTH):
            return None
        return _outputs()

    monkeypatch.setattr(service, "_run_inference", run)
    result = asyncio.run(getattr(service, handler)(_request(metadata)))

    assert seen == [BOTH] or set(seen[0]) == set(BOTH) and len(seen[0]) == len(BOTH)
    if handler == "_handle_json_output":
        assert "scad" in result["predictions"]
        assert result["predictions"]["scad"]["probability"] == pytest.approx(0.5)
        html = CustomPredictionService.report_html(result)
        assert html != NO_VIDEO_HTML
        assert "No video could be extracted" not in html
        assert "0.500" in html
    else:
        page = base64.b64decode(result["htmlBase64"]).decode()
        assert "No video could be extracted" not in page
        assert "0.500" in page
