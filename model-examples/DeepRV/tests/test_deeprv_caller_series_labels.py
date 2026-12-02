"""A partial caller label must not drop the other series DeepRV would score."""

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

RIGHT = "1.2.840.113619.2.55.1"
OTHER = "1.2.840.113619.2.55.2"
BOTH = [RIGHT, OTHER]


def _series():
    rows = []
    for uid in BOTH:
        item = pydicom.Dataset()
        item.SeriesInstanceUID = uid
        rows.append(item)
    return rows


def test_one_labeled_series_does_not_drop_the_unlabeled_series(monkeypatch):
    manifest = json.loads((ROOT / "data/model_info.json").read_text())
    assert manifest["supportedAdditionalMetadata"] == []
    service = CustomPredictionService.__new__(CustomPredictionService)
    service._class_mapping = json.loads((ROOT / "models/class_mapping.json").read_text())
    rows = _series()
    calls = {"n": 0}

    def read(_stream):
        item = rows[calls["n"]]
        calls["n"] += 1
        return item

    monkeypatch.setattr(logic.pydicom, "dcmread", read)
    monkeypatch.setattr(service, "_is_valid_base64", lambda value: True)
    monkeypatch.setattr(service, "_is_valid_dicom", lambda value: True)
    seen = []

    def run(dicoms):
        uids = [str(item.SeriesInstanceUID) for item in dicoms]
        seen.append(uids)
        if set(uids) != set(BOTH) or len(uids) != len(BOTH):
            raise RuntimeError("series set changed")
        return 0.2

    monkeypatch.setattr(service, "_run_inference", run)
    request = PredictRequest(
        seriesInstanceImages={1: {1: "eA=="}, 2: {1: "eA=="}},
        additionalMetadata={RIGHT: {"status": "diagnostic", "main_structure": "Right Coronary"}},
        outputMode="JSON",
    )

    json_result = asyncio.run(service._handle_json_output(request))
    assert seen == [BOTH] or (len(seen) == 1 and set(seen[0]) == set(BOTH))
    assert "No video" not in json.dumps(json_result)

    calls["n"] = 0
    seen.clear()
    monkeypatch.setattr(logic.HTMLParser, "generate_detection_results", lambda data: "scored-both")
    html_result = asyncio.run(service._handle_html_output(request))
    assert len(seen) == 1 and set(seen[0]) == set(BOTH) and len(seen[0]) == 2
    page = base64.b64decode(html_result["htmlBase64"]).decode()
    assert page == "scored-both"
