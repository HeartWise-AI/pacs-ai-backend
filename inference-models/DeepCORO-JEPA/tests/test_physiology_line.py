"""DeepCORO-JEPA 2.2.9 (display only): final reading rules fr5.

The predicted LAD FFR/iFR has its own statement, `final_reading.physiology`, printed after the vessel lines. The LAD line
gives the angiographic reading only, in words and colour. The calls and their thresholds are unchanged. All values here
are invented.
"""
from __future__ import annotations

import json
import re
from html import unescape

import pytest

import final_reading as fr
from coronary_report import category
from logic import FINAL_READING_RULES, CustomPredictionService
from report_input import ResultError, predictions_of
from test_final_reading import DOM, PHYS, SERVICE, seg
from test_possible_state import _preds

ABNORMAL = {**PHYS, "ffr_abnormal_prob": 0.721743, "ifr_abnormal_prob": 0.935347}
NORMAL = {**PHYS, "ffr": 0.913, "ifr": 0.957, "ffr_abnormal": False, "ifr_abnormal": False,
          "ffr_abnormal_prob": 0.142, "ifr_abnormal_prob": 0.031}
LABELS = {"en": "Predicted physiology (LAD)", "fr": "Physiologie prédite (IVA)"}


def reading(segments: dict, phys: dict | None = None, rules: str = "fr5") -> dict:
    return fr.final_reading({"segments": segments, **({"lad_physiology": phys} if phys else {})}, rules=rules)


def result(segments: dict, phys: dict | None = ABNORMAL, side: str | None = None) -> dict:
    """A stored 2.2.9 result: {segment: (shown %, state)} on a study read as normal, with these LAD FFR/iFR outputs.
    `side`: the only coronary side sent."""
    prob = {g: 0.95 if state == "severe" else 0.0001 for g, (_, state) in segments.items()}
    preds = _preds(prob={"mid_lad": 0.0001, **prob})
    for g, (pct, state) in segments.items():
        preds["segments"][g].update({"display_pct": pct, "display_state": state, "significant": state != "not_flagged",
                                     "display_category": category(pct)})
    if phys is None:
        preds.pop("lad_physiology")
    else:
        preds["lad_physiology"].update(phys)
    if side:
        views = {f"sop{i}": f"{side} Coronary" for i in range(3)}
        CustomPredictionService.apply_side_check(preds, views, list(views), None)
    preds["coronary_dominance"] = dict(DOM)
    CustomPredictionService.add_final_reading(preds, enabled=True)
    return json.loads(json.dumps(preds))


def rows_of(html: str) -> list[tuple[str, str, str]]:
    """(colour, label, text) of each line printed in the final reading box."""
    box = html.split('id="final-reading"')[1].split("</section>")[0]
    return [(c, unescape(a), unescape(b)) for c, a, b in
            re.findall(r'<dt><i class="dot (\w+)"></i>([^<]*)</dt><dd>([^<]*)</dd>', box)]


def visible(html: str) -> str:
    html = re.sub(r"<style>.*?</style>", "", html, flags=re.S)
    return unescape(re.sub(r"<[^>]+>", " ", html) + " ".join(re.findall(r'title="([^"]*)"', html)))


# -- the statement ----------------------------------------------------------

def test_abnormal_physiology_without_a_severe_lad_segment_does_not_change_the_lad_line():
    """2.2.8 opened the LAD line with "severe by predicted FFR" and drew it red, here with a ~40% stenosis."""
    segments = {"prox_lad": seg(22), "mid_lad": seg(42)}
    got = reading(segments, ABNORMAL)
    lad = got["lines"][1]
    assert lad == reading(segments)["lines"][1]
    assert (lad["en"], lad["band"]) == ("mid LAD mild ~40%; mild disease elsewhere", "yellow")
    assert lad["fr"] == "IVA moyenne légère ~40 % ; atteinte légère ailleurs"
    assert got["physiology"] == {
        "label_en": LABELS["en"], "label_fr": LABELS["fr"], "call": "abnormal", "band": "yellow",
        "values": {"ffr": {"value": 0.756, "abnormal": True, "abnormal_prob": 0.721743},
                   "ifr": {"value": 0.823, "abnormal": True, "abnormal_prob": 0.935347}},
        "text": {"en": "predicted FFR 0.76 and iFR 0.82 abnormal (prox and mid LAD; probability abnormal ~70% and ~90%)",
                 "fr": "FFR prédite 0,76 et iFR prédite 0,82 anormales (IVA proximale et moyenne ; probabilité anormale "
                       "~70 % et ~90 %)"}}
    moderate = reading({"mid_lad": seg(55)}, ABNORMAL)["lines"][1]
    assert (moderate["en"], moderate["band"]) == ("mid LAD moderate ~60%", "yellow")


def test_abnormal_physiology_with_a_severe_lad_segment():
    got = reading({"mid_lad": seg(78, "severe")}, ABNORMAL)
    lad = got["lines"][1]
    assert (lad["en"], lad["fr"], lad["band"]) == ("mid LAD severe ~80%", "IVA moyenne sévère ~80 %", "red")
    assert got["physiology"] == reading({"mid_lad": seg(0)}, ABNORMAL)["physiology"]  # the same statement in both cases


def test_physiology_that_is_not_abnormal_is_stated_too():
    got = reading({"mid_lad": seg(0)}, NORMAL)["physiology"]
    assert (got["call"], got["band"]) == ("not_abnormal", "")
    assert got["text"] == {
        "en": "predicted FFR 0.91 and iFR 0.96 not abnormal (prox and mid LAD; probability abnormal ~10% and <5%)",
        "fr": "FFR prédite 0,91 et iFR prédite 0,96 non anormales (IVA proximale et moyenne ; probabilité anormale "
              "~10 % et <5 %)"}


@pytest.mark.parametrize("off, en, fr_text", [
    ("ifr", "predicted FFR 0.76 abnormal, iFR 0.82 not abnormal (", "FFR prédite 0,76 anormale, iFR prédite 0,82 non anormale ("),
    ("ffr", "predicted FFR 0.76 not abnormal, iFR 0.82 abnormal (", "FFR prédite 0,76 non anormale, iFR prédite 0,82 anormale ("),
])
def test_one_abnormal_index_is_enough_as_before_and_the_other_is_named(off, en, fr_text):
    got = reading({"mid_lad": seg(0)}, {**ABNORMAL, f"{off}_abnormal": False})["physiology"]
    assert (got["call"], got["band"]) == ("abnormal", "yellow")
    assert got["text"]["en"].startswith(en) and got["text"]["fr"].startswith(fr_text)


def test_the_call_is_the_one_of_the_rules_before():
    for ffr in (True, False):
        for ifr in (True, False):
            phys = {**ABNORMAL, "ffr_abnormal": ffr, "ifr_abnormal": ifr}
            assert (reading({}, phys)["physiology"]["call"] == "abnormal") == (fr.physiology_phrase(phys, "fr3") is not None)


def test_no_output_or_no_left_run_gives_no_statement():
    for phys in (None, {**NORMAL, "assessed": False, "not_assessed_reason": "no left coronary run"}):
        got = reading({"mid_lad": seg(42)}, phys)
        assert "physiology" not in got and "hysiolog" not in got["en"] + got["fr"] and got["en"].count("\n") == 4


def test_it_is_printed_after_the_vessels_and_before_the_dominance():
    got = reading({"mid_lad": seg(42)}, ABNORMAL)
    assert [x["vessel"] for x in got["lines"]] == ["left_main", "lad", "lcx", "rca", "dominance"]  # not one more vessel
    for lang, sep in (("en", ": "), ("fr", " : ")):
        text = got[lang].split("\n")
        assert len(text) == 6 and text[4] == f"{LABELS[lang]}{sep}{got['physiology']['text'][lang]}."
        assert text[5].startswith("Dominance")


def test_no_wording_calls_the_physiology_severe():
    for phys in (ABNORMAL, NORMAL, {**ABNORMAL, "ifr_abnormal": False}, {**ABNORMAL, "ffr_abnormal": False}):
        got = reading({"mid_lad": seg(42)}, phys)
        assert "severe" not in got["en"] and "sévère" not in got["fr"]


# -- the headline, the report and the stored result --------------------------

def test_the_headline_follows_the_angiographic_reading_only():
    """Abnormal physiology, no severe segment: the diagnosis says "No severe segment", no line is red, and nothing but the
    statement differs from the same study with normal physiology."""
    mild = {"mid_lad": (42, "not_flagged")}
    abnormal, normal = result(mild), result(mild, NORMAL)
    text = SERVICE.diagnosis_text(abnormal)
    assert " No severe segment." in text and "severe by" not in text
    assert (" RCA: no significant disease. Predicted physiology (LAD): predicted FFR 0.76 and iFR 0.82 abnormal (prox and mid "
            "LAD; probability abnormal ~70% and ~90%). Dominance: ") in text
    assert abnormal["final_reading"]["lines"] == normal["final_reading"]["lines"]
    assert not any(x["band"] == "red" for x in abnormal["final_reading"]["lines"])
    assert abnormal["segments"] == normal["segments"]
    severe = SERVICE.diagnosis_text(result({"mid_lad": (78, "severe")}))
    assert " Severe (≥70%, left main ≥50%, or occluded): Mid LAD 78%." in severe


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_the_report_of_the_contradiction_case(lang):
    preds = predictions_of({"predictions": result({"mid_lad": (42, "not_flagged")})})
    assert preds["final_reading"]["rules"] == FINAL_READING_RULES == "fr5"
    html = SERVICE.report_html(preds, lang)
    rows = rows_of(html)
    for code in ("en", "fr") if lang is None else (lang,):
        labels = [label for _, label, _ in rows]
        at = labels.index(LABELS[code])
        assert rows[at] == ("yellow", LABELS[code], preds["final_reading"]["physiology"]["text"][code] + ".")
        assert labels[at - 1] == {"en": "RCA", "fr": "CD"}[code] and labels[at + 1] == "Dominance"
        lad = rows[labels.index({"en": "LAD", "fr": "IVA"}[code])]
        assert lad[0] == "yellow" and "FFR" not in lad[2]
    assert not any(colour == "red" for colour, _, _ in rows)
    text = visible(html)
    assert "severe by" not in text and "sévère selon" not in text
    # the schema keeps its halo, tag and legend; its hover text is the statement
    assert html.count('class="phys-halo"') == 2 and html.count('<g class="phys-tag">') == 1
    title = re.search(r'class="phys-halo"[^>]*><title>([^<]*)</title>', html).group(1)
    assert ("Predicted FFR 0.76 and iFR 0.82 abnormal" in title) == (lang != "fr")
    assert ("FFR prédite 0,76 et iFR prédite 0,82 anormales" in title) == (lang != "en")
    assert say_own_line(html, lang)


def say_own_line(html: str, lang: str | None) -> bool:
    words = "La FFR/iFR prédite de l'IVA a sa propre ligne" if lang == "fr" else "The predicted LAD FFR/iFR has its own line"
    return words in " ".join(visible(html).split())


def test_the_report_of_physiology_that_is_not_abnormal():
    html = SERVICE.report_html(predictions_of({"predictions": result({"mid_lad": (78, "severe")}, NORMAL)}), "en")
    rows = {label: (colour, text) for colour, label, text in rows_of(html)}
    assert rows["LAD"] == ("red", "mid LAD severe ~80%.")
    colour, text = rows[LABELS["en"]]
    assert colour == "none" and "not abnormal" in text and "<5%" in text
    assert 'class="phys-halo"' not in html


def test_no_physiology_output_draws_no_line():
    preds = predictions_of({"predictions": result({"mid_lad": (42, "not_flagged")}, None)})
    assert "physiology" not in preds["final_reading"]
    assert LABELS["en"] not in SERVICE.report_html(preds) and LABELS["en"] not in SERVICE.diagnosis_text(preds)


def test_left_runs_only_keep_the_statement():
    preds = predictions_of({"predictions": result({"mid_lad": (42, "not_flagged")}, side="Left")})
    lines = {x["vessel"]: x["en"] for x in preds["final_reading"]["lines"]}
    assert lines["rca"] == "not imaged" and lines["lad"].startswith("mid LAD mild ~40%")
    assert preds["final_reading"]["physiology"]["call"] == "abnormal"


def test_right_runs_only_give_no_statement():
    preds = predictions_of({"predictions": result({}, side="Right")})
    lines = {x["vessel"]: x["en"] for x in preds["final_reading"]["lines"]}
    assert lines["lad"] == "not imaged" and "physiology" not in preds["final_reading"]
    for lang in (None, "en", "fr"):
        assert not {LABELS["en"], LABELS["fr"]} & {label for _, label, _ in rows_of(SERVICE.report_html(preds, lang))}


def test_the_stored_statement_is_checked():
    preds = result({"mid_lad": (42, "not_flagged")})
    assert predictions_of({"predictions": json.loads(json.dumps(preds))})
    for change in ("call", "band", None):
        bad = json.loads(json.dumps(preds))
        if change:
            bad["final_reading"]["physiology"][change] = "not_abnormal"
        else:
            del bad["final_reading"]["physiology"]
        with pytest.raises(ResultError, match="predictions.final_reading"):
            predictions_of({"predictions": bad})
    old = json.loads(json.dumps(preds))  # not a field of the rules before
    old["final_reading"] = {**fr.final_reading(old, rules="fr4"), "physiology": preds["final_reading"]["physiology"]}
    with pytest.raises(ResultError, match="predictions.final_reading"):
        predictions_of({"predictions": old})


@pytest.mark.parametrize("rules", ["fr2", "fr3", "fr4"])
def test_the_rules_before_keep_the_phrase_on_the_lad_line(rules):
    got = reading({"mid_lad": seg(78, "severe")}, ABNORMAL, rules)
    assert "physiology" not in got
    assert got["lines"][1]["en"].startswith("severe by predicted FFR") and got["lines"][1]["band"] == "red"
