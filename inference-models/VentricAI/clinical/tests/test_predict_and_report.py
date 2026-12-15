"""/inference/predict end to end with stand-in models (no fitted files), form-value checks, and
/inference/render-report of stored results."""
from __future__ import annotations

import base64
import copy
import json
import math
import os
import sys
from pathlib import Path

import numpy as np
import pytest
from fastapi.testclient import TestClient

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import logic  # noqa: E402
from logic import CustomPredictionService, InputError, category, form_fields, parse_values  # noqa: E402
from ventricai_validate import spec  # noqa: E402


class FakeModel:
    """Stands in for a fitted TabPFN classifier: a fixed P(outcome), records the rows it was given."""

    def __init__(self, p: float):
        self.p, self.rows = p, []

    def predict_proba(self, X):
        self.rows.append(np.array(X))
        return np.array([[1 - self.p, self.p]] * len(X))


def form(**overrides) -> dict:
    values = {"age": "67", "diabetes": "1", "urgent": "0", "creatinine_pre": "94", "egfr": "66",
              "hemoglobin_pre": "145", "hematocrit_pre": "0.44", "wbc_pre": "7.5", "rdw_pct": "13.2",
              "qtc_ms": "452", "ventricular_rate_bpm": "71"}
    values.update(overrides)
    return {k: v for k, v in values.items() if k in form_fields()}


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
    t = {o.model: o.thresholds for o in logic.outcomes()}
    aki, mace, hf = logic.MODEL_NAMES
    # AKI below rule-out (low), MACE exactly at rule-in (high: >= counts), HF between (intermediate)
    fakes = {aki: FakeModel(t[aki]["se90_rule_out"] / 2), mace: FakeModel(round(t[mace]["sp90_rule_in"], 4) + 0.0001),
             hf: FakeModel((t[hf]["se90_rule_out"] + t[hf]["sp90_rule_in"]) / 2)}
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    for name, fake in fakes.items():
        monkeypatch.setitem(CustomPredictionService.models, name, fake)
    return fakes


def _predict(client, mode, metadata=None):
    body = {"outputMode": mode, "seriesInstanceImages": {1: {0: base64.b64encode(b"not read").decode()}},
            "additionalMetadata": form() if metadata is None else metadata}
    response = client.post("/inference/predict", json=body)
    assert response.status_code == 200, response.text
    return response.json()["data"]


def test_served_models_are_the_three_outcomes_of_one_stage():
    names = [o.model for o in logic.outcomes()]
    assert [n.split("_")[0] for n in names] == ["aki", "mace", "hf"]
    assert {n.split("_")[1] for n in names} == {logic.STAGE}


def test_form_fields_fill_every_input_of_the_served_models():
    used = {c for n in logic.MODEL_NAMES for c in spec.inputs(n)}
    assert {c for f in form_fields() for c in logic.columns(f)} == used


def test_model_info_declares_the_form_fields():
    info = json.loads((ROOT / "data" / "model_info.json").read_text())
    assert info["supportedAdditionalMetadata"] == logic.supported_additional_metadata()
    required = {m["id"] for m in info["supportedAdditionalMetadata"] if m["required"]}
    assert required == {"diabetes", "urgent"} & set(form_fields())


def test_blank_values_are_missing_and_required_ones_are_refused():
    values = parse_values(form(creatinine_pre="", egfr=None))
    assert math.isnan(values["creatinine_pre"]) and math.isnan(values["egfr"])
    with pytest.raises(InputError, match="required"):
        parse_values(form(diabetes=""))


@pytest.mark.parametrize("field, raw, message", [
    ("creatinine_pre", "abc", "is not a number"),
    ("creatinine_pre", "1.2", "outside the plausible range"),     # mg/dL typed into a umol/L field
    ("hematocrit_pre", "44", "outside the plausible range"),      # % typed into an L/L field
    ("diabetes", "2", r"enter 1 \(yes\) or 0 \(no\)"),
    ("qtc_ms", "nan", "is not a number"),
])
def test_bad_values_are_refused(field, raw, message):
    with pytest.raises(InputError, match=message):
        parse_values(form(**{field: raw}))


def test_comma_decimal_and_numbers_are_read():
    assert parse_values(form(hematocrit_pre="0,44"))["hematocrit_pre"] == 0.44
    assert parse_values({**form(), "wbc_pre": 7.5})["wbc_pre"] == 7.5


def test_category_uses_rule_out_and_rule_in_thresholds():
    t = {"se90_rule_out": 0.02, "youden": 0.05, "sp90_rule_in": 0.10}
    assert [category(p, t) for p in (0.0199, 0.02, 0.0999, 0.10)] == ["low", "intermediate", "intermediate", "high"]


def test_json_predict(client, served):
    data = _predict(client, "JSON", form(creatinine_pre=""))
    entries = {e["outcome"]: e for e in data["predictions"]["outcomes"]}
    assert [entries[o]["category"] for o in ("aki", "mace", "hf")] == ["low", "high", "intermediate"]
    if "creatinine_pre" in form_fields():
        assert data["predictions"]["inputs"]["creatinine_pre"] is None
        assert "creatinine_pre" in entries["aki"]["missingInputs"]
        assert "Not entered" in data["modelRecommendations"]["en"]
    assert "research use only" in data["diagnosis"]
    # each model got one float64 row, its inputs in the fitted order, NaN where blank
    for o in logic.outcomes():
        row = served[o.model].rows[-1]
        assert row.shape == (1, len(o.inputs)) and row.dtype == np.float64
        expected = logic.model_values(parse_values(form(creatinine_pre="")))
        assert np.array_equal(row[0], np.array([expected[c] for c in o.inputs]), equal_nan=True)


def test_invalid_value_gives_a_not_scored_answer(client, served):
    data = _predict(client, "JSON", form(hemoglobin_pre="14.5"))   # g/dL typed into g/L
    assert data["predictions"] == {} and "not scored" in data["diagnosis"]
    assert data["modelRecommendations"]["presentable"] is False


def test_html_predict_and_render_report_agree(client, served):
    stored = _predict(client, "JSON")
    html = base64.b64decode(_predict(client, "HTML")["htmlBase64"]).decode()
    assert "Research use only" in html and "Values used" in html
    assert "Risque prédit" not in html and "Usage en recherche" not in html   # English unless PACS_AI_REPORT_LANGUAGES has fr
    rendered = client.post("/inference/render-report", json={"result": stored})
    assert rendered.status_code == 200, rendered.text
    page = rendered.json()["data"]
    page = base64.b64decode(page["htmlBase64"]).decode() if isinstance(page, dict) else page
    assert page == html


@pytest.mark.parametrize("tamper", [
    lambda r: r["predictions"]["outcomes"][0].__setitem__("probability", 0.9),
    lambda r: r["predictions"]["outcomes"][1].__setitem__("category", "low"),
    lambda r: r["predictions"]["inputs"].__setitem__("qtc_ms", 999),
    lambda r: r["modelRecommendations"].__setitem__("en", "<script>x</script>"),
    lambda r: r.__setitem__("diagnosis", "edited"),
])
def test_render_report_refuses_a_result_this_model_did_not_write(client, served, tamper):
    stored = _predict(client, "JSON")
    edited = copy.deepcopy(stored)
    tamper(edited)
    assert client.post("/inference/render-report", json={"result": edited}).status_code != 200


def test_an_angiogram_field_fills_both_versions_of_its_column():
    if "ai_lvef_pct" not in form_fields():
        pytest.skip("the clinical model reads no angiogram AI value")
    by_column = logic.model_values(parse_values(form(ai_lvef_pct="42.5", ai_calcif_burden="1.25", ai_occlusion_any="1")))
    assert by_column["ai_lvef_pct_aki"] == by_column["ai_lvef_pct_macehf"] == 42.5
    assert by_column["ai_calcif_burden_aki"] == by_column["ai_calcif_burden_macehf"] == 1.25
    assert by_column["ai_occlusion_any_aki"] == by_column["ai_occlusion_any_macehf"] == 1.0
    assert math.isnan(by_column["ai_stenosis_burden"])
    with pytest.raises(InputError, match="outside the plausible range"):
        parse_values(form(ai_calcif_burden="14"))   # within the AKI range (15), outside the MACE/HF one (13)


def test_clinical_model_does_not_ask_for_angiogram_values():
    if logic.STAGE != "noai":
        pytest.skip("angiogram model")
    assert not [f for f in form_fields() if f.startswith("ai_")]


def test_model_facts_present_for_viewer():
    """api-pacs hides a model from the viewer when /inference/model-facts fails."""
    import json as _json
    from pathlib import Path as _Path
    facts = _json.loads((_Path(__file__).resolve().parents[1] / "data" / "model_facts.json").read_text())
    assert facts["en"]["Summary"]["Name"].startswith("VENTRIC-AI")
    assert facts["automaticRunLabels"] == []
    info = _json.loads((_Path(__file__).resolve().parents[1] / "data" / "model_info.json").read_text())
    assert facts["en"]["Summary"]["Version"] == info["version"]
    assert "ECG result" not in _json.dumps(info)
