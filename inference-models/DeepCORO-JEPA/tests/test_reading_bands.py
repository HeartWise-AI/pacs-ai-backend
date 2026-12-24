"""DeepCORO-JEPA 2.2.9 (display only): final reading rules fr4, kept by fr5.

The word of a stenosis follows the number the reader sees: ~10-40% mild, ~50-65% moderate, from 70% severe (left main
from 50%). A segment that is not severe never shows "~70%" (left main "~50%"). The flags, the states, the shown % and
the wording of a possible significant lesion are those of fr3. The FFR/iFR line of fr5 is in test_physiology_line.py.
Stored results keep their text.
"""
from __future__ import annotations

import json
import re
from pathlib import Path

import pytest

import final_reading as fr
from coronary_report import category, segment_tip
from logic import CustomPredictionService
from report_input import ResultError, predictions_of
from test_final_reading import DOM, PHYS, SERVICE, _result, seg
from test_possible_state import _preds

FIXTURES = Path(__file__).parent / "fixtures"


def line(g, v, vessel, rules="fr4", **more):
    reading = fr.final_reading({"segments": {g: v}, **more}, rules=rules)
    return next(x for x in reading["lines"] if x["vessel"] == vessel)


def shown(pcts: dict) -> dict:
    """A 2.2.9 result with these shown % on segments that are not flagged."""
    preds = _preds(prob={g: 0.0001 for g in pcts})
    for g, pct in pcts.items():
        assert preds["segments"][g]["display_state"] == "not_flagged"
        preds["segments"][g].update({"display_pct": pct, "display_category": category(pct)})
    preds["coronary_dominance"] = dict(DOM)
    CustomPredictionService.add_final_reading(preds, enabled=True)
    return predictions_of({"predictions": json.loads(json.dumps(preds))})


@pytest.mark.parametrize("pct, en, fr_text, severity", [
    (30, "mid RCA mild ~30%", "CD moyenne légère ~30 %", "mild"),
    (34, "mid RCA mild ~30%", "CD moyenne légère ~30 %", "mild"),
    (44, "mid RCA mild ~40%", "CD moyenne légère ~40 %", "mild"),          # last % shown as ~40%
    (45, "mid RCA moderate ~50%", "CD moyenne modérée ~50 %", "moderate"),  # first % shown as ~50%
    (49, "mid RCA moderate ~50%", "CD moyenne modérée ~50 %", "moderate"),
    (50, "mid RCA moderate ~50%", "CD moyenne modérée ~50 %", "moderate"),
    (64, "mid RCA moderate ~60%", "CD moyenne modérée ~60 %", "moderate"),
    (65, "mid RCA moderate ~65%", "CD moyenne modérée ~65 %", "moderate"),
    (69, "mid RCA moderate ~65%", "CD moyenne modérée ~65 %", "moderate"),
])
def test_the_word_follows_the_number_shown(pct, en, fr_text, severity):
    got = line("mid_rca", seg(pct), "rca")
    assert (got["en"], got["fr"], got["band"]) == (en, fr_text, "yellow")
    assert shown({"mid_rca": pct})["segments"]["mid_rca"]["display_severity"] == severity


def test_severe_starts_at_70_as_before():
    assert line("mid_rca", seg(70, "severe"), "rca")["en"] == "mid RCA severe ~70%"
    assert line("mid_rca", seg(95, "severe"), "rca")["en"] == "mid RCA critical ~90%"
    assert line("mid_rca", seg(70, "severe"), "rca")["band"] == "red"


def test_left_main():
    for pct, text in ((49, "left main mild ~45%"), (45, "left main mild ~45%"), (44, "left main mild ~40%")):
        got = line("left_main", seg(pct), "left_main")
        assert (got["en"], got["band"]) == (text, "yellow")
    assert line("left_main", seg(49), "left_main")["fr"] == "tronc commun léger ~45 %"
    for pct in (50, 60, 72):  # severe from 50%, worded as before
        v = seg(pct, "severe")
        assert line("left_main", v, "left_main") == line("left_main", v, "left_main", rules="fr3")
        assert line("left_main", v, "left_main")["band"] == "red" and fr.severity(v, "left_main") == "severe"


def test_every_percentage_agrees_with_its_word():
    for g in fr.NAME_EN:
        a = 50 if g == "left_main" else 70
        for pct in range(1, 100):
            v = seg(pct, "severe" if pct >= a else "not_flagged")
            v["display_severity"] = fr.severity(v, g)
            n = fr.rounded_pct(v)
            assert v["display_severity"] == ("severe" if n >= a else "moderate" if n >= 50 else "mild"), (g, pct, n)
            assert abs(n - pct) <= 9


def test_mild_disease_below_30_is_still_summed_up():
    got = fr.final_reading({"segments": {"prox_rca": seg(29), "mid_rca": seg(42), "dist_rca": seg(0)}}, rules="fr4")["lines"][3]
    assert got["en"] == "mid RCA mild ~40%; mild disease elsewhere" and got["fr"] == "CD moyenne légère ~40 % ; atteinte légère ailleurs"
    assert line("mid_rca", seg(29), "rca")["en"] == "mild disease, no significant stenosis"


@pytest.mark.parametrize("v, g", [(seg(42, "possible"), "prox_lcx"), (seg(23, "possible"), "D2"), (seg(93, "severe"), "mid_lad"),
                                  (seg(100, "severe", occluded=True, occlusion_tag="CTO", calcif=True), "mid_lcx"),
                                  (seg(75, "severe", thrombus=True), "mid_rca"), (seg(0), "mid_rca")])
def test_possible_severe_and_occluded_lesions_read_as_in_fr3(v, g):
    preds = {"segments": {g: v}, "lad_physiology": PHYS}
    assert fr.final_reading(preds, rules="fr4")["lines"] == fr.final_reading(preds, rules="fr3")["lines"]


def test_a_result_of_2_2_9():
    preds = shown({"left_main": 47, "prox_rca": 30, "mid_rca": 47, "dist_rca": 68})
    assert preds["final_reading"]["rules"] == "fr5"
    segs = preds["segments"]
    assert [segs[g]["display_severity"] for g in ("left_main", "prox_rca", "mid_rca", "dist_rca")] == [
        "mild", "mild", "moderate", "moderate"]
    assert "display_severity" not in segs["lvp"]
    # the bins of 1.4.0 stay: the chat and the viewer choose which lesions they list with them
    assert [segs[g]["display_category"] for g in ("left_main", "prox_rca", "mid_rca", "dist_rca")] == [
        "moderate", "moderate", "moderate", "intermediate"]
    for lang, mild, moderate in ((None, "Mild · Légère", "Moderate · Modérée"), ("en", "Mild", "Moderate"), ("fr", "Légère", "Modérée")):
        html = SERVICE.report_html(preds, lang)
        rows = {name: (value.replace("\u00a0", " "), word) for name, value, word in re.findall(
            r'<tr title="[^"]*"><td>([^<]+)</td><td class="num">([^<]*)</td><td class="cat"><span class="[^"]*">([^<]*)</span>', html)}
        prox, mid, dist, lm = (("CD proximale", "CD moyenne", "CD distale", "Tronc commun") if lang == "fr" else
                               ("Proximal RCA", "Mid RCA", "Distal RCA", "Left main"))
        sp = " " if lang == "fr" else ""
        assert rows[prox] == (f"~30{sp}%", mild) and rows[lm] == (f"~45{sp}%", mild)
        assert rows[mid] == (f"~50{sp}%", moderate) and rows[dist] == (f"~65{sp}%", moderate)
        schema = html.split('<svg class="schema"')[1].split("</svg>")[0].replace("\u00a0", " ")
        assert f"~65{sp}%</text>" in schema and f"~70{sp}%" not in schema
        body = html.split("</style>")[1]
        assert "30-49" not in body and "30–49" not in body and "50-69" not in body and "ntermédiaire" not in body
        assert "fr5" in body
    assert "ntermediate" not in SERVICE.report_html(preds, "en")
    tip = segment_tip("mid_rca", segs["mid_rca"], {}, None, None)
    assert "shown 47% (Moderate (~50-65%))" in tip


def test_the_stored_severity_is_checked():
    preds = shown({"mid_rca": 47})
    for change in ("mild", "critical", None):
        bad = json.loads(json.dumps(preds))
        if change:
            bad["segments"]["mid_rca"]["display_severity"] = change
        else:
            del bad["segments"]["mid_rca"]["display_severity"]
        with pytest.raises(ResultError, match="mid_rca.display_severity"):
            predictions_of({"predictions": bad})
    old = json.loads(json.dumps(preds))
    old["final_reading"] = fr.final_reading(old, rules="fr3")
    with pytest.raises(ResultError, match="display_severity"):
        predictions_of({"predictions": old})  # not a field of an fr3 result


def test_no_number_of_the_model_changes():
    """Against the same result without a final reading: one text and one word per segment are added."""
    preds, plain = _result(prob={"mid_lad": 0.9, "D2": 0.161133}), _preds(prob={"mid_lad": 0.9, "D2": 0.161133})
    plain = json.loads(json.dumps(plain))
    for g, v in preds["segments"].items():
        assert {k: x for k, x in v.items() if k != "display_severity"} == plain["segments"][g]


@pytest.mark.parametrize("name", ["v19_2.2.7", "v19_2.2.8"])
@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_stored_results_render_byte_for_byte_as_2_2_8_drew_them(name, lang):
    """The pages were written by the 2.2.8 code. The 2.2.8 result (invented values) has a segment in every band of fr3."""
    stored = json.loads((FIXTURES / f"stored_{name}_response.json").read_text(encoding="utf-8"))
    preds = predictions_of(stored)
    page = (FIXTURES / f"stored_{name}_report{'_' + lang if lang else ''}.html").read_text(encoding="utf-8")
    assert SERVICE.report_html(preds, lang) + "\n" == page
    if name == "v19_2.2.8":
        assert SERVICE.diagnosis_text(preds) == stored["diagnosis"]
        assert "moderate ~30%" in stored["diagnosis"] and "intermediate ~70%" in stored["diagnosis"]
