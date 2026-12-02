"""A partial caller label must not drop the other series CathEF would score."""

import asyncio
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
OTHER = "1.2.840.113619.2.55.2"
BOTH = {LEFT, OTHER}


@pytest.fixture
def service(monkeypatch):
    monkeypatch.setattr(
        CustomPredictionService,
        "_class_mapping",
        json.loads((ROOT / "models/class_mapping.json").read_text()),
        raising=False,
    )
    monkeypatch.setattr(CustomPredictionService, "models", {})
    monkeypatch.setattr(CustomPredictionService, "is_initialized", False)
    return CustomPredictionService.__new__(CustomPredictionService)


def _series():
    rows = []
    for uid in (LEFT, OTHER):
        item = pydicom.Dataset()
        item.SeriesInstanceUID = uid
        rows.append(item)
    return rows


@pytest.mark.parametrize("handler", ["_handle_json_output", "_handle_html_output"])
def test_one_labeled_series_does_not_drop_the_unlabeled_series(service, monkeypatch, handler):
    manifest = json.loads((ROOT / "data/model_info.json").read_text())
    assert manifest["supportedAdditionalMetadata"] == []
    monkeypatch.setattr(service, "_decode_dicoms", lambda request: _series())
    seen = []

    def run(dicoms):
        uids = [str(item.SeriesInstanceUID) for item in dicoms]
        seen.append(uids)
        if set(uids) != BOTH:
            return None
        return {"Value": torch.tensor(55.0), "y_true_cat": torch.tensor(0.1)}

    monkeypatch.setattr(service, "_run_inference", run)
    request = PredictRequest(
        seriesInstanceImages={1: {1: "eA=="}, 2: {1: "eA=="}},
        additionalMetadata={LEFT: {"status": "diagnostic", "main_structure": "Left Coronary"}},
        outputMode="JSON",
    )
    result = asyncio.run(getattr(service, handler)(request))

    assert len(seen) == 1 and set(seen[0]) == BOTH and len(seen[0]) == 2
    if handler == "_handle_json_output":
        assert result["predictions"]["LVEF"]["value"] == 55.0
        assert "No video" not in result["diagnosis"]
    else:
        import base64

        page = base64.b64decode(result["htmlBase64"]).decode()
        assert "No video could be extracted" not in page
        assert "55" in page
