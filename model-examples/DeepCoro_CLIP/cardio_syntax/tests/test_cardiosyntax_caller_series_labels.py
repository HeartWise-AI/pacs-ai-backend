"""A partial caller label must not drop the other series CardioSyntax HTML would score.

JSON output reads seriesInstanceMetadata, which the API fills from retrieved DICOM
tags, so that handler is not part of this caller-metadata path.
"""

import asyncio
import base64
import json
import sys
from pathlib import Path

import pydicom

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import logic
from logic import CustomPredictionService
from utils.http_utils import PredictRequest

LEFT = "1.2.840.113619.2.55.1"
RIGHT = "1.2.840.113619.2.55.2"
BOTH = [LEFT, RIGHT]


def test_one_labeled_series_does_not_drop_the_unlabeled_series(monkeypatch):
    manifest = json.loads((ROOT / "data/model_info.json").read_text())
    assert manifest["supportedAdditionalMetadata"] == []
    service = CustomPredictionService.__new__(CustomPredictionService)
    rows = []
    for uid in BOTH:
        item = pydicom.Dataset()
        item.SeriesInstanceUID = uid
        rows.append(item)
    calls = {"n": 0}

    def read(_stream):
        item = rows[calls["n"]]
        calls["n"] += 1
        return item

    monkeypatch.setattr(logic.pydicom, "dcmread", read)
    seen = []

    def run(dicoms):
        uids = [str(item.SeriesInstanceUID) for item in dicoms]
        seen.append(uids)
        if set(uids) != set(BOTH) or len(uids) != len(BOTH):
            return None
        return {"global": 3.0}

    monkeypatch.setattr(service, "_run_inference", run)
    monkeypatch.setattr(service, "_process_predictions", lambda probability: {"global": 3.0})
    monkeypatch.setattr(service, "_get_diagnosis", lambda predictions: "scored from both runs")
    monkeypatch.setattr(service, "_get_recommendations", lambda predictions, language="en": "scored")
    monkeypatch.setattr(logic.HTMLParser, "generate_detection_results", lambda data: data["diagnosis"])
    request = PredictRequest(
        seriesInstanceImages={1: {1: "eA=="}, 2: {1: "eA=="}},
        additionalMetadata={LEFT: {"status": "diagnostic", "main_structure": "Left Coronary"}},
        outputMode="HTML",
    )
    result = asyncio.run(service._handle_html_output(request))

    assert len(seen) == 1 and set(seen[0]) == set(BOTH) and len(seen[0]) == 2
    page = base64.b64decode(result["htmlBase64"]).decode()
    assert "No video" not in page
    assert page == "scored from both runs"
