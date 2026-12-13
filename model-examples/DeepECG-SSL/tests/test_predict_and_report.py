"""/inference/predict end to end without weights (a stand-in for the WCR heads), and /inference/render-report
of its stored results."""
from __future__ import annotations

import base64
import copy
import json
import os
import sys
from pathlib import Path

import numpy as np
import pytest
import torch
from fastapi.testclient import TestClient

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(Path(__file__).resolve().parent))

import ecg_fixtures as fx  # noqa: E402
from logic import PATTERN_HEAD, CustomPredictionService, output_registry, preprocess  # noqa: E402
from models.wcr import read_patterns  # noqa: E402
from report_input import NO_ECG_HTML, NO_ECG_RESULT  # noqa: E402
from utils.ecg_waveform import read_signal  # noqa: E402

PATTERNS = read_patterns()["patterns"]
FIELDS = {"id", "head", "label", "category", "task", "probability", "threshold", "positive"}


class FakeHeads:
    """Stands in for models.wcr.WcrHeads: fixed probabilities, records what it was given."""

    heads = ["wcr_77_classes", "wcr_lvef_equal_under_40", "wcr_lvef_under_50", "wcr_afib_5y"]

    def __init__(self, values: dict[str, float], patterns: dict[str, float]):
        self.values, self.patterns, self.seen = values, patterns, None

    def __call__(self, signals: torch.Tensor, heads=None) -> dict[str, torch.Tensor]:
        self.seen = signals
        row = torch.tensor([[self.patterns.get(p, 0.01) for p in PATTERNS]])
        return {PATTERN_HEAD: row, **{h: torch.tensor([[v]]) for h, v in self.values.items()}}


@pytest.fixture(scope="module")
def client():
    cwd = os.getcwd()
    os.chdir(ROOT)
    try:
        import main
    finally:
        os.chdir(cwd)
    return TestClient(main.app)


@pytest.fixture
def served(monkeypatch):
    # LVEF <= 40 just under its 0.002 cutoff, LVEF < 50 above 0.032, AFib exactly at 0.231 (>= is positive).
    fake = FakeHeads({"wcr_lvef_equal_under_40": 0.0019994, "wcr_lvef_under_50": 0.5, "wcr_afib_5y": 0.231},
                     {"Sinusal": 0.95, "Brugada": 0.99, "Regular": 0.10})
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    monkeypatch.setitem(CustomPredictionService.models, "wcr", fake)
    return fake


def _request(mode: str, datasets=None) -> dict:
    datasets = datasets if datasets is not None else [fx.waveform_dicom(fx.smooth_counts())]
    return {"outputMode": mode, "seriesInstanceImages": {
        1: {k: base64.b64encode(fx.to_bytes(ds)).decode() for k, ds in enumerate(datasets)}}}


def _predict(client, mode, datasets=None):
    response = client.post("/inference/predict", json=_request(mode, datasets))
    assert response.status_code == 200, response.text
    return response.json()["data"]


def test_registry_has_the_three_heads_then_the_77_patterns_with_the_ssl_thresholds():
    outputs = output_registry()
    assert [(o.id, o.threshold) for o in outputs[:3]] == [
        ("wcr_lvef_equal_under_40", 0.002), ("wcr_lvef_under_50", 0.032), ("wcr_afib_5y", 0.231)]
    assert [o.id for o in outputs[3:]] == PATTERNS and len(PATTERNS) == 77
    assert [o.id for o in outputs if o.threshold is None] == ["Brugada"]
    assert all(o.category for o in outputs[3:])


def test_json_predict_reports_every_output_with_its_flag(client, served):
    data = _predict(client, "JSON")
    heads = {h["id"]: h for h in data["predictions"]["heads"]}
    assert len(heads) == 80 and all(set(h) == FIELDS for h in heads.values())
    assert heads["wcr_lvef_equal_under_40"]["positive"] is False
    assert heads["wcr_lvef_under_50"]["positive"] is True
    assert heads["wcr_afib_5y"]["positive"] is True
    assert heads["Sinusal"]["positive"] is True and heads["Regular"]["positive"] is False
    assert heads["Brugada"]["positive"] is None and heads["Brugada"]["threshold"] is None
    assert data["predictions"]["input"]["samplingFrequencyHz"] == 500
    assert "LVEF < 50% positive" in data["diagnosis"]
    assert "Au-dessus du seuil" in data["modelRecommendations"]["fr"]
    # the heads got the preprocessed signal of the waveform: (1, 2500, 12) float32
    expected = preprocess(read_signal(fx.waveform_dicom(fx.smooth_counts()))[0])
    assert served.seen.shape == (1, 2500, 12) and served.seen.dtype == torch.float32
    assert np.array_equal(served.seen[0].numpy(), expected)


def test_the_earliest_readable_waveform_is_scored(client, served):
    broken = fx.waveform_dicom(fx.smooth_counts(seconds=8), acquisition="20250101000000")
    early = fx.waveform_dicom(fx.smooth_counts(seed=1), acquisition="20260101080000")
    late = fx.waveform_dicom(fx.smooth_counts(seed=2), acquisition="20260101120000")
    _predict(client, "JSON", [late, broken, early])
    assert np.array_equal(served.seen[0].numpy(), preprocess(read_signal(early)[0]))


def test_a_study_without_a_waveform_gets_the_no_ecg_answer(client, served):
    other = fx._base(fx.SECONDARY_CAPTURE, "OT")
    assert _predict(client, "JSON", [other]) == NO_ECG_RESULT
    html = base64.b64decode(_predict(client, "HTML", [other])["htmlBase64"]).decode()
    assert html == NO_ECG_HTML


def test_render_report_redraws_the_html_of_a_stored_result(client, served):
    stored = _predict(client, "JSON")
    html = base64.b64decode(_predict(client, "HTML")["htmlBase64"]).decode()
    response = client.post("/inference/render-report", json={"result": stored})
    assert response.status_code == 200, response.text
    assert base64.b64decode(response.json()["data"]["htmlBase64"]).decode() == html
    assert "0.001999" in html and "0.0020000" in html   # low cutoff: every decimal shown
    assert html.count("<tr>") > 77


@pytest.mark.parametrize("tamper", [
    lambda r: r["predictions"]["heads"][0].update(positive=True),
    lambda r: r["predictions"]["heads"][1].update(probability=0.0001),
    lambda r: r["predictions"]["heads"].pop(),
    lambda r: r.update(diagnosis="edited"),
    lambda r: r["modelRecommendations"].update(en="<script>x</script>"),
])
def test_render_report_refuses_a_result_this_model_did_not_write(client, served, tamper):
    stored = _predict(client, "JSON")
    edited = copy.deepcopy(stored)
    tamper(edited)
    response = client.post("/inference/render-report", json={"result": edited})
    assert response.status_code == 422, response.text


def test_render_report_of_the_no_ecg_answer(client):
    response = client.post("/inference/render-report", json={"result": json.loads(json.dumps(NO_ECG_RESULT))})
    assert base64.b64decode(response.json()["data"]["htmlBase64"]).decode() == NO_ECG_HTML


def test_model_info_and_facts_are_served(client):
    info = client.get("/inference/model-info").json()["data"]
    assert info["modelId"] == "DeepECG_SSL" and info["supportedAdditionalMetadata"] == []
    assert client.get("/inference/model-facts").json()["data"]["en"]["Summary"]["Name"] == "DeepECG-SSL"
