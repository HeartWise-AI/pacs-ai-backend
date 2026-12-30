"""No text of this container says that a lesion was flagged by the model and is to be verified (owner's decision, 2026-12-28), in
English or French, whatever the gender, number or punctuation; and 2.2.14 changes words only: every other field of the sample
results is the one the code of 2.2.13 wrote (fixtures/stored_v19_2.2.13_responses.json). Invented values.
"""
from __future__ import annotations

import json
import re
from html import unescape
from pathlib import Path

import pytest

import final_reading as fr
from coronary_report import SEGMENT_NAMES
from report_input import predictions_of
from test_final_reading import DOM, SERVICE
from test_possible_state import _preds

ROOT = Path(__file__).resolve().parents[1]
FIXTURES = Path(__file__).parent / "fixtures"
STORED_2_2_13 = FIXTURES / "stored_v19_2.2.13_responses.json"
FLAG_WORDS = re.compile(r"flagged\W+by\s+the\s+model|signalé(?:e|s|es)?\W+par\s+le\s+modèle|flagged\W+(?:by\s+the\s+model|by\s+AI)?\W*(?:is\s+|are\s+)?to\s+(?:be\s+)?verif|"
                        r"signalé(?:e|s|es)?\W+(?:par\s+le\s+modèle)?\W*à\s+vérifier", re.I)
LANGUAGES = (None, "en", "fr")


def flag_words(text: str) -> list[str]:
    """Every occurrence, also across a tag, an entity, a line break or a non-breaking space."""
    text = unescape(re.sub(r"<style>.*?</style>", " ", text, flags=re.S))
    return [m.group(0) for t in (text, re.sub(r"<[^>]*>", " ", text)) for m in FLAG_WORDS.finditer(t)]


def strings(x) -> list[str]:
    if isinstance(x, dict):
        return [s for v in x.values() for s in strings(v)]
    return [s for v in x for s in strings(v)] if isinstance(x, list) else [x] if isinstance(x, str) else []


def answer(preds: dict, side: str | None = None, dominance: dict = DOM) -> dict:
    """What a JSON-mode predict stores, from the output of `postprocess`."""
    views = {f"sop{i}": f"{side} Coronary" for i in range(3)} if side else None
    SERVICE.apply_side_check(preds, views, list(views or ["sop0"]), None)
    preds["coronary_dominance"] = dict(dominance)
    SERVICE.add_final_reading(preds, enabled=True)
    return json.loads(json.dumps({"diagnosis": SERVICE.diagnosis_text(preds), "predictions": SERVICE.public(preds),
                                  "modelRecommendations": SERVICE.recommendations(preds)}))


LEFT = {**DOM, "call": "left", "left_votes": 4, "right_votes": 1, "mean_left_probability": 0.8}


def answers() -> dict:
    """{case: stored answer}, from invented raw outputs of the network."""
    segments = [g for g in SEGMENT_NAMES if g != "lvp"]
    flagged = lambda estimate: dict(prob=dict.fromkeys(segments, 0.13), severity=dict.fromkeys(segments, estimate))
    mixed = dict(prob={"prox_lad": 0.9, "mid_lad": 0.14, "D2": 0.161133, "mid_rca": 0.9, "om1": 0.2, "bx": 0.2, "dist_lcx": 0.1},
                 severity={"D2": 15.1, "mid_rca": 60.0, "om1": 30.0, "bx": 26.0, "dist_lcx": 5.0, "prox_rca": 27.0})
    findings = _preds(**mixed, ffr_logit=2.0, ifr_logit=2.0)
    for g in ("mid_lad", "om1"):
        findings["segments"][g].update({"calcif": True, "thrombus": True})
    # one of two branches with the same % is flagged; then stents and occlusions, each on a flagged and on another segment
    branches = dict(prob={"om1": 0.2, "D1": 0.2}, severity=dict.fromkeys(("om1", "bx", "D1", "D2"), 30.0))
    stents = dict(prob={"D1": 0.2, "om1": 0.2, "mid_rca": 0.9}, severity={"D1": 30.0, "om1": 30.0, "mid_rca": 60.0},
                  stent=dict.fromkeys(("D1", "prox_rca"), 0.9), occluded=dict.fromkeys(("mid_lcx", "mid_rca"), 0.9), cto={"mid_rca": 0.9})
    return {"flagged_and_unflagged_branches": answer(_preds(**branches)), "stents_and_occlusions": answer(_preds(**stents)),
            "quiet": answer(_preds()), "mixed": answer(_preds(**mixed)), "mixed_left_dominant": answer(_preds(**mixed), dominance=LEFT),
            "left_runs_only": answer(_preds(**mixed, ffr_logit=2.0, ifr_logit=2.0), "Left"),
            "right_runs_only": answer(_preds(**mixed), "Right"), "findings": answer(findings),
            **{f"all_flagged_estimate_{x:g}": answer(_preds(**flagged(x))) for x in (2.0, 15.0, 28.0, 39.0)}}


CASES = answers()


def test_the_cases_have_flagged_lesions_in_every_band():
    possible = {(g == "left_main", v["display_severity"]) for a in CASES.values() for g, v in a["predictions"]["segments"].items()
                if v.get("display_state") == "possible"}
    assert {(False, x) for x in ("mild", "mild_to_moderate", "moderate")} | {(True, "mild"), (True, "mild_to_moderate")} <= possible


def test_the_cases_have_mixed_branches_stents_and_occlusions():
    segs = CASES["flagged_and_unflagged_branches"]["predictions"]["segments"]
    for flagged, other in (("om1", "bx"), ("D1", "D2")):
        assert [segs[g]["display_state"] for g in (flagged, other)] == ["possible", "not_flagged"]
        assert segs[flagged]["display_pct"] == segs[other]["display_pct"]
    segs = CASES["stents_and_occlusions"]["predictions"]["segments"]
    assert {g: v["display_state"] for g, v in segs.items() if v.get("possible_stent")} == {"prox_rca": "not_flagged", "D1": "possible"}
    assert {g: v["occlusion_tag"] for g, v in segs.items() if v.get("occluded")} == {"mid_lcx": "acute/other", "mid_rca": "CTO"}


def test_the_possible_stent_sentence_is_kept():
    stored = CASES["stents_and_occlusions"]
    names = [SEGMENT_NAMES[g] for g, v in stored["predictions"]["segments"].items() if v.get("possible_stent")]
    assert f" Possible stent (grade may be unreliable): {', '.join(names)}." in stored["diagnosis"]
    html = SERVICE.report_html(predictions_of(stored), "en")
    assert f"Possible stent: {', '.join(names)}. The grade may be unreliable after PCI." in html
    french = unescape(SERVICE.report_html(predictions_of(stored), "fr"))
    assert "Stent possible : " in french and "Le degré peut être peu fiable après ICP." in french


@pytest.mark.parametrize("words", [
    "mid LCx mild to moderate ~40% (flagged by the model, to verify)", "1 flagged by the model (to verify)", "Flagged by the model, to verify: shown",
    "(signalée par le modèle, à vérifier)", "signalé par le modèle, à vérifier", "signalées par le modèle, à vérifier", "signalés par le modèle, à vérifier",
    "Signalée par le modèle, à\u00a0vérifier", "la mention signalée, à vérifier", "marked as flagged, to verify", "flagged by the model</span>, <b>to verify"])
def test_the_search_finds_every_form(words):
    assert flag_words(words)


@pytest.mark.parametrize("case", CASES)
def test_no_text_of_a_new_result_has_the_flag_words(case):
    stored = CASES[case]
    assert [w for s in strings(stored) for w in flag_words(s)] == []
    for lang in LANGUAGES:
        html = SERVICE.report_html(predictions_of(stored), lang)
        assert flag_words(html) == [] and ">Flagged</span>" not in html and ">Signalée</span>" not in html


@pytest.mark.parametrize("lang", LANGUAGES)
@pytest.mark.parametrize("path", [*sorted(FIXTURES.glob("stored_*_response.json")), ROOT / "docs/examples/predict_response_json.json"],
                         ids=lambda p: p.name)
def test_no_page_of_a_stored_result_has_the_flag_words(path, lang):
    """Results of every version, 2.2.11 (fr7) included, whose stored text has them."""
    assert flag_words(SERVICE.report_html(predictions_of(json.loads(path.read_text(encoding="utf-8"))), lang)) == []


def test_what_the_container_serves_about_itself_does_not_have_them():
    facts = json.loads((ROOT / "data/model_facts.json").read_text(encoding="utf-8"))
    changes = facts["en"].pop("Changelogs")  # the entries before 2.2.14 are history
    assert [w for s in strings([facts, changes["2.2.14"], changes["2.3.0"], changes["2.3.1"]]) for w in flag_words(s)] == []
    document = json.loads((ROOT / "docs/openapi.json").read_text(encoding="utf-8"))
    document["paths"]["/inference/model-facts"]["get"]["responses"]["200"]["content"]["application/json"]["example"]["data"]["en"].pop("Changelogs")
    assert [w for s in strings(document) for w in flag_words(s)] == []
    assert flag_words((ROOT / "docs/examples/predict_report.html").read_text(encoding="utf-8")) == []


def without_texts(stored: dict) -> dict:
    """The answer without what 2.2.14 may change: the diagnosis, the name of the rules and the lines of the reading."""
    out = json.loads(json.dumps(stored))
    del out["diagnosis"]
    reading = out["predictions"]["final_reading"]
    del reading["rules"], reading["en"], reading["fr"]
    for x in reading["lines"]:
        del x["en"], x["fr"]
    return out


@pytest.mark.parametrize("case", CASES)
def test_every_field_that_is_not_a_text_is_the_one_2_2_13_wrote(case):
    old, new = json.loads(STORED_2_2_13.read_text(encoding="utf-8"))[case], CASES[case]
    assert (old["predictions"]["final_reading"]["rules"], new["predictions"]["final_reading"]["rules"]) == ("fr8", "fr9")
    assert json.dumps(without_texts(new)) == json.dumps(without_texts(old))  # the order of the keys too
    if case != "quiet" and "right" not in case:
        assert flag_words(old["diagnosis"]) and flag_words(old["predictions"]["final_reading"]["fr"])


@pytest.mark.parametrize("case", CASES)
def test_only_the_heading_changes_in_the_diagnosis_after_the_reading(case):
    """Severe segments, chances, possible stents, segments not imaged and lesion flags are said in the words of 2.2.13."""
    after = lambda text: re.search(r" (?:No severe segment\.|Severe \(≥70%).*", text).group(0)
    old = after(json.loads(STORED_2_2_13.read_text(encoding="utf-8"))[case]["diagnosis"])
    assert after(CASES[case]["diagnosis"]) == old.replace(" Flagged by the model, to verify (shown below 70%, left main 45%): ",
                                                          " Stenosis flagged but shown below 70% (left main 45%): ")


def as_stored(html: str, rules: str) -> str:
    """A page of a new result, naming the rules an earlier result was stored with."""
    return html.replace("Final reading (fr9)", f"Final reading (fr9; stored as {rules})").replace(
        "Lecture finale (fr9)", f"Lecture finale (fr9 ; enregistrée en {rules})")


@pytest.mark.parametrize("case", CASES)
def test_a_result_stored_by_2_2_13_is_accepted_and_drawn_like_a_new_one(case):
    """Its stored text is checked against its own rules (fr8) and not changed; the page is that of 2.2.14."""
    stored = json.loads(STORED_2_2_13.read_text(encoding="utf-8"))[case]
    preds = predictions_of(stored)
    assert SERVICE.diagnosis_text(preds) == stored["diagnosis"]
    for lang in LANGUAGES:
        assert SERVICE.report_html(preds, lang) == as_stored(SERVICE.report_html(predictions_of(CASES[case]), lang), "fr8")
    assert preds["final_reading"] == stored["predictions"]["final_reading"]


def test_a_result_stored_by_2_2_11_is_accepted_and_drawn_with_the_new_words():
    stored = json.loads((FIXTURES / "stored_v19_2.2.11_response.json").read_text(encoding="utf-8"))
    preds = predictions_of(stored)
    assert preds["final_reading"]["rules"] == "fr7" and flag_words(preds["final_reading"]["en"])
    assert SERVICE.diagnosis_text(preds) == stored["diagnosis"]
    new = json.loads(json.dumps(preds))
    SERVICE.add_final_reading(new, enabled=True)
    assert new["final_reading"]["rules"] == "fr9"
    assert without_texts({"diagnosis": "", "predictions": new}) == without_texts({"diagnosis": "", "predictions": preds})
    for lang in LANGUAGES:
        assert SERVICE.report_html(preds, lang) == as_stored(SERVICE.report_html(new, lang), "fr7")


@pytest.mark.parametrize("rules, drawn", [("fr1", "fr1"), ("fr2", "fr2"), ("fr3", "fr3"), ("fr7", "fr9"), ("fr8", "fr9"), ("fr9", "fr9")])
def test_the_rules_a_page_is_drawn_with(rules, drawn):
    assert fr.drawn_rules(rules) == drawn
