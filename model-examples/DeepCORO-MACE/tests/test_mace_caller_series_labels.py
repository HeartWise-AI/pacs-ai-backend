"""Caller view labels must not drop series before MACE probabilities are computed."""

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
from utils.http_utils import PredictRequest

LEFT = "1.2.840.113619.2.55.1"
RIGHT = "1.2.840.113619.2.55.2"
BOTH = {LEFT, RIGHT}


@pytest.fixture
def service(monkeypatch):
    mapping = json.loads((ROOT / "models/class_mapping.json").read_text())
    monkeypatch.setattr(CustomPredictionService, "_class_mapping", mapping, raising=False)
    monkeypatch.setattr(
        CustomPredictionService,
        "model_config",
        json.loads((ROOT / "models/config.json").read_text()),
        raising=False,
    )
    monkeypatch.setattr(CustomPredictionService, "models", {})
    monkeypatch.setattr(CustomPredictionService, "is_initialized", False)
    monkeypatch.setattr(torch.cuda, "is_available", lambda: False)
    built = CustomPredictionService.__new__(CustomPredictionService)
    built._mapping = mapping
    return built


def _series():
    rows = []
    for uid, series_time in ((LEFT, "090000"), (RIGHT, "091000")):
        item = pydicom.Dataset()
        item.SeriesInstanceUID = uid
        item.SeriesTime = series_time
        rows.append(item)
    return rows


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
    monkeypatch.setattr(service, "_decode_dicoms", lambda request: _series())
    seen = []

    def run(dicoms):
        uids = [str(item.SeriesInstanceUID) for item in dicoms]
        seen.append(uids)
        if set(uids) != BOTH or len(uids) != len(BOTH):
            return None
        return {head: torch.tensor([[0.0]]) for head in service._mapping}

    monkeypatch.setattr(service, "_run_inference", run)
    result = asyncio.run(getattr(service, handler)(_request(metadata)))

    assert len(seen) == 1 and set(seen[0]) == BOTH and len(seen[0]) == len(BOTH)
    if handler == "_handle_json_output":
        assert result["predictions"]["primary"]["compositeMace"]["probability"] == 0.5
        assert "No video" not in result["diagnosis"]
    else:
        page = base64.b64decode(result["htmlBase64"]).decode()
        assert "No video could be extracted" not in page
        assert "0.500" in page
