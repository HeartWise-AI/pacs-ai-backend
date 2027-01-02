"""The combined score of 1.1.0: group limits, rounding, results stored by 1.0.x, and the words of the report."""
from __future__ import annotations

import copy
import json
import re
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import risk_score as risk  # noqa: E402
from logic import CustomPredictionService  # noqa: E402
from report_input import ResultError  # noqa: E402
from utils.http_utils import JsonPredictionResponse  # noqa: E402

# JSON results written by the 1.0.6 code for invented model outputs
STORED_106 = json.loads((ROOT / "tests/fixtures/stored_1.0.6.json").read_text(encoding="utf-8"))
BANNED = re.compile(r"flagged by|to verify|to check|signal[ée]e?s? par|[àa] v[ée]rifier|suggested by|please|sigmo[iï]d|"
                    r"veuillez|Above 0\.5|Au-dessus de 0,5|\b(Yes|No|Oui|Non)\b</|_binary|!(?!DOCTYPE)", re.IGNORECASE)
HEADS = {"urgentRevascularization": "mace_urgent_revascularization_binary",
         "nonFatalMyocardialInfarction": "mace_non_fatal_mi_binary",
         "completeCoronaryOcclusion": "complete_occlusion_coronary_disease_binary"}


@pytest.fixture
def service(monkeypatch):
    mapping = json.loads((ROOT / "models/class_mapping.json").read_text(encoding="utf-8"))
    monkeypatch.setattr(CustomPredictionService, "_class_mapping", mapping, raising=False)
    return CustomPredictionService()


def _primary(revascularization, infarction=0.0, occlusion=0.0) -> dict:
    return {key: {"probability": p} for key, p in zip(risk.OUTCOMES, (revascularization, infarction, occlusion))}


def _result(service, preds) -> dict:
    return json.loads(JsonPredictionResponse(diagnosis=service._diagnosis_text(preds),
                                             predictions=service._format_predictions(preds),
                                             modelRecommendations=service._recommendations(preds)).model_dump_json())


def _preds(service, value: float) -> dict:
    """Model outputs whose combined score is `value`."""
    preds = {head: 0.0 for head in service._class_mapping}
    return {**preds, HEADS["urgentRevascularization"]: value}


@pytest.mark.parametrize("value, group", [
    (0.0, "low"), (0.219, "low"), (0.22, "intermediate"), (0.221, "intermediate"),
    (0.519, "intermediate"), (0.52, "high"), (0.521, "high"), (1.0, "high")])
def test_group_limits(value, group):
    for position in range(3):
        score = risk.risk_score(_primary(*[value if i == position else 0.0 for i in range(3)]))
        assert (score["value"], score["group"]) == (value, group)


def test_value_is_rounded_to_three_decimals_before_the_group():
    # 1 - 0.95 * 0.9 * 0.913 = 0.219385 and 1 - 0.95 * 0.9 * 0.912 = 0.22024
    assert risk.risk_score(_primary(0.05, 0.1, 0.087))["value"] == 0.219
    # 1 - 0.9 * 0.867 = 0.2197, low before rounding and 0.22 after it
    assert risk.risk_score(_primary(0.1, 0.133)) | {"validation": None} == {
        "name": "Combined risk score", "value": 0.22, "group": "intermediate", "cutoffs": {"low": 0.22, "high": 0.52},
        "outcomes": ["urgentRevascularization", "nonFatalMyocardialInfarction", "completeCoronaryOcclusion"],
        "validation": None}


def test_the_score_uses_the_stored_probabilities_not_the_raw_ones(service):
    preds = {**_preds(service, 0.2199), HEADS["nonFatalMyocardialInfarction"]: 0.0004}
    assert service._format_predictions(preds)["riskScore"]["value"] == 0.22
    preds[HEADS["urgentRevascularization"]] = 0.2194  # raw 0.21971, which would round to 0.22
    assert service._format_predictions(preds)["riskScore"]["value"] == 0.219


@pytest.mark.parametrize("value, text", [(0.132, "0.13"), (0.214, "0.21"), (0.216, "0.216"), (0.219, "0.219"),
                                         (0.22, "0.22"), (0.515, "0.515"), (0.519, "0.519"), (0.52, "0.52")])
def test_the_score_shown_never_reads_as_another_group(value, text):
    assert risk.shown(value, "en") == text and risk.shown(value, "fr") == text.replace(".", ",")
    for step in range(1001):
        assert risk.risk_group(float(risk.shown(step / 1000, "en"))) == risk.risk_group(step / 1000)


def test_groups_add_up_to_the_validation_set():
    assert sum(n for n, _, _ in risk.GROUPS.values()) == risk.VALIDATION_N == 262
    assert sum(events for _, events, _ in risk.GROUPS.values()) == risk.VALIDATION_EVENTS == 75
    for group, (n, events, shown) in risk.GROUPS.items():
        measured = 100 * (n - events if group == "low" else events) / n
        assert abs(shown - measured) <= 0.5
        assert group == "intermediate" or shown <= measured  # an NPV or PPV is never rounded up


@pytest.mark.parametrize("case", STORED_106)
def test_only_the_risk_score_and_the_sentences_differ_from_1_0_6(service, case):
    new, old = _result(service, case["outputs"]), case["result"]
    assert list(new) == list(old) and list(new["modelRecommendations"]) == list(old["modelRecommendations"])
    score = new["predictions"].pop("riskScore")
    assert json.dumps(new["predictions"]) == json.dumps(old["predictions"])  # the order of the keys too
    assert risk.risk_score(old["predictions"]["primary"]) == score
    assert new["modelRecommendations"]["presentable"] is True


@pytest.mark.parametrize("lang", [None, "en", "fr"])
@pytest.mark.parametrize("case", STORED_106)
def test_a_1_0_x_result_gets_the_new_report(service, case, lang):
    html = CustomPredictionService.report_html(case["result"], lang)
    assert html == CustomPredictionService.report_html(_result(service, case["outputs"]), lang)
    assert html == service._render_html(case["outputs"], lang)


def test_a_1_0_x_result_is_checked_like_a_new_one():
    good = STORED_106[0]["result"]
    for change in (lambda r: r.update(diagnosis=r["diagnosis"] + "<b>"),
                   lambda r: r["modelRecommendations"].update(en="<script>"),
                   lambda r: r["modelRecommendations"].update(fr=None),
                   lambda r: r["predictions"].update(thresholdNote="x"),
                   lambda r: r["predictions"]["primary"]["compositeMace"].update(probability=0.701),
                   lambda r: r["predictions"]["primary"]["compositeMace"].update(threshold=0.4),
                   lambda r: r["predictions"]["exploratory"]["nonFatalStroke"].update(name="x"),
                   lambda r: r["predictions"].update(riskScore=risk.risk_score(r["predictions"]["primary"])),
                   lambda r: r["predictions"].update(extra=1)):
        result = copy.deepcopy(good)
        change(result)
        with pytest.raises(ResultError):
            CustomPredictionService.report_html(result)


WORDS = {
    0.1: ("Low risk: urgent revascularization, infarction or complete coronary occlusion within 1 year",
          "In validation, 136 of 152 exams in this group had none of these events (NPV 89%)",
          "Risque faible : revascularisation urgente, infarctus ou occlusion coronaire complète à 1 an",
          "En validation, 136 examens sur 152 de ce groupe n'ont eu aucun de ces événements (VPN 89 %)"),
    0.4: ("Intermediate risk: urgent revascularization, infarction or complete coronary occlusion within 1 year",
          "In validation, 29 of 62 exams in this group had one of these events (47%)",
          "Risque intermédiaire : revascularisation urgente, infarctus ou occlusion coronaire complète à 1 an",
          "En validation, 29 examens sur 62 de ce groupe ont eu un de ces événements (47 %)"),
    0.7: ("High risk: urgent revascularization, infarction or complete coronary occlusion within 1 year",
          "In validation, 30 of 48 exams in this group had one of these events (PPV 62%)",
          "Risque élevé : revascularisation urgente, infarctus ou occlusion coronaire complète à 1 an",
          "En validation, 30 examens sur 48 de ce groupe ont eu un de ces événements (VPP 62 %)"),
}


@pytest.mark.parametrize("value", WORDS)
def test_words(service, value):
    line_en, evidence_en, line_fr, evidence_fr = (text.replace(" :", "\u00a0:").replace(" %", "\u00a0%")
                                                  for text in WORDS[value])
    preds = _preds(service, value)
    result = _result(service, preds)
    assert result["diagnosis"] == line_en
    recommendations = result["modelRecommendations"]
    assert recommendations["en"] == f"<strong>{line_en}.</strong> {evidence_en}. {risk.CAUTION['en']}"
    assert recommendations["fr"] == f"<strong>{line_fr}.</strong> {evidence_fr}. {risk.CAUTION['fr']}"
    english, french = service._render_html(preds), service._render_html(preds, "fr")
    for html, line, subscores, caution, other in (
            (english, line_en, "Experimental subscores", risk.CAUTION["en"], "Risque"),
            (french, line_fr, "Sous-scores expérimentaux", risk.CAUTION["fr"], "risk")):
        assert html.count(line) == html.count(subscores) == html.count(caution) == 1
        assert other not in html.split("</style>")[1]
    assert f"Combined risk score {value:.2f} (" in english
    assert f"Score de risque combiné {value:.2f} (".replace(".", ",") in french
    for text in (english, french, json.dumps(recommendations, ensure_ascii=False), result["diagnosis"]):
        assert not BANNED.search(text), BANNED.search(text)


def test_french_typography_and_numbers(service):
    for value in WORDS:
        body = re.sub(r"<[^>]*>", "|", service._render_html(_preds(service, value), "fr").split("</style>")[1])
        assert not re.search(r"\d\.\d", body)
        assert not re.search(r"[^\u00a0][:%]", body)
    facts = json.loads((ROOT / "data/model_facts.json").read_text(encoding="utf-8"))
    assert facts["fr"]["Historique"].keys() == facts["en"]["Changelogs"].keys()
    assert not BANNED.search(json.dumps(facts["fr"], ensure_ascii=False))
