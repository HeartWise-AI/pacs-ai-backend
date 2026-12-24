"""DeepCORO-JEPA 2.2.11 (display only): the stenosis scale of final reading rules fr7 (owner decisions, 2026-12-24), kept by
fr8 (2.2.12), whose words for a flagged lesion are in test_flagged_wording.py.

Below 30% mild, 30-49 mild to moderate, 50-69 moderate, 70-89 severe, 90-99 critical, occluded as before. The left main is
severe from 45%, critical from 90%. The word follows the exact `display_pct`, and the number printed next to it
never crosses a limit of its band. A lesion the model flags but shows below 70% (left main 45%) reads like any other, with
a flag. The FFR/iFR line is in test_physiology_line.py. Stored results of 2.2.8 and earlier keep their text.
"""
from __future__ import annotations

import json
import re
from html import unescape
from pathlib import Path

import pytest

import final_reading as fr
from coronary_report import SEGMENT_NAMES, SEGMENT_NAMES_FR, category
from logic import CustomPredictionService
from report_input import ResultError, predictions_of
from test_final_reading import DOM, SERVICE, _result, seg
from test_possible_state import _preds

FIXTURES = Path(__file__).parent / "fixtures"
FLAG_EN, FLAG_FR = "flagged by the model, to verify", "à vérifier"
SEVERITIES = {"normal", "mild", "mild_to_moderate", "moderate", "severe", "critical", "occluded"}


def line(g, v, vessel, rules="fr8"):
    reading = fr.final_reading({"segments": {g: v}}, rules=rules)
    return next(x for x in reading["lines"] if x["vessel"] == vessel)


def study(segments: dict) -> dict:
    """A 2.2.12 result as stored: {segment: (shown %, state)}; 100 is an occluded segment. P is above the severe
    display threshold where the display calibration needs it: from 70%, left main from 50% (45-49% is below it)."""
    preds = _preds(prob={g: 0.95 if pct >= (50 if g == "left_main" else 70) else 0.0001 for g, (pct, _) in segments.items()})
    for g, (pct, state) in segments.items():
        v = preds["segments"][g]
        v.update({"display_pct": pct, "display_state": state, "significant": state != "not_flagged",
                  "display_category": category(pct, pct == 100)})
        if pct == 100:
            v.update({"occluded": True, "occluded_prob": 0.9, "occlusion_tag": "acute/other"})
    preds["coronary_dominance"] = dict(DOM)
    CustomPredictionService.add_final_reading(preds, enabled=True)
    return predictions_of({"predictions": json.loads(json.dumps(preds))})


def state_of(g: str, pct: int) -> str:
    return "severe" if pct >= (45 if g == "left_main" else 70) else "not_flagged"


# -- the scale ----------------------------------------------------------------

# every limit on both sides, and the examples of the owner: shown %, EN, FR, display_severity, colour
SCALE = [
    (30, "mild to moderate ~30%", "légère à modérée ~30 %", "mild_to_moderate", "yellow"),
    (42, "mild to moderate ~40%", "légère à modérée ~40 %", "mild_to_moderate", "yellow"),
    (44, "mild to moderate ~40%", "légère à modérée ~40 %", "mild_to_moderate", "yellow"),
    (45, "mild to moderate ~45%", "légère à modérée ~45 %", "mild_to_moderate", "yellow"),
    (47, "mild to moderate ~45%", "légère à modérée ~45 %", "mild_to_moderate", "yellow"),
    (49, "mild to moderate ~45%", "légère à modérée ~45 %", "mild_to_moderate", "yellow"),
    (50, "moderate ~50%", "modérée ~50 %", "moderate", "yellow"),
    (64, "moderate ~60%", "modérée ~60 %", "moderate", "yellow"),
    (68, "moderate ~65%", "modérée ~65 %", "moderate", "yellow"),
    (69, "moderate ~65%", "modérée ~65 %", "moderate", "yellow"),
    (70, "severe ~70%", "sévère ~70 %", "severe", "red"),
    (84, "severe ~80%", "sévère ~80 %", "severe", "red"),
    (88, "severe ~85%", "sévère ~85 %", "severe", "red"),
    (89, "severe ~85%", "sévère ~85 %", "severe", "red"),
    (90, "critical ~90%", "critique ~90 %", "critical", "red"),
    (94, "critical ~90%", "critique ~90 %", "critical", "red"),
    (95, "critical ~95%", "critique ~95 %", "critical", "red"),
    (99, "critical ~95%", "critique ~95 %", "critical", "red"),
]


@pytest.mark.parametrize("pct, en, fr_text, severity, band", SCALE)
def test_the_word_follows_the_exact_percentage(pct, en, fr_text, severity, band):
    got = line("mid_rca", seg(pct, state_of("mid_rca", pct)), "rca")
    assert (got["en"], got["fr"], got["band"]) == (f"mid RCA {en}", f"CD moyenne {fr_text}", band)
    v = study({"mid_rca": (pct, state_of("mid_rca", pct))})["segments"]["mid_rca"]
    assert (v["display_severity"], v["display_pct"]) == (severity, pct)  # the exact % is stored


@pytest.mark.parametrize("pct, en, fr_text, severity, band", [
    (28, "mild disease, no significant stenosis", "atteinte légère, sans sténose significative", "mild", "yellow"),
    (30, "left main mild to moderate ~30%", "tronc commun léger à modéré ~30 %", "mild_to_moderate", "yellow"),
    (44, "left main mild to moderate ~40%", "tronc commun léger à modéré ~40 %", "mild_to_moderate", "yellow"),
    (45, "left main severe ~50%", "tronc commun sévère ~50 %", "severe", "red"),
    (47, "left main severe ~50%", "tronc commun sévère ~50 %", "severe", "red"),
    (49, "left main severe ~50%", "tronc commun sévère ~50 %", "severe", "red"),
    (50, "left main severe ~50%", "tronc commun sévère ~50 %", "severe", "red"),
    (54, "left main severe ~50%", "tronc commun sévère ~50 %", "severe", "red"),
    (55, "left main severe ~60%", "tronc commun sévère ~60 %", "severe", "red"),
    (69, "left main severe ~70%", "tronc commun sévère ~70 %", "severe", "red"),
    (70, "left main severe ~70%", "tronc commun sévère ~70 %", "severe", "red"),
    (72, "left main severe ~70%", "tronc commun sévère ~70 %", "severe", "red"),
    (88, "left main severe ~85%", "tronc commun sévère ~85 %", "severe", "red"),
    (89, "left main severe ~85%", "tronc commun sévère ~85 %", "severe", "red"),
    (90, "left main critical ~90%", "tronc commun critique ~90 %", "critical", "red"),
    (99, "left main critical ~95%", "tronc commun critique ~95 %", "critical", "red"),
])
def test_the_left_main_is_severe_from_45_and_critical_from_90(pct, en, fr_text, severity, band):
    got = line("left_main", seg(pct, state_of("left_main", pct)), "left_main")
    assert (got["en"], got["fr"], got["band"]) == (en, fr_text, band)
    v = study({"left_main": (pct, state_of("left_main", pct))})["segments"]["left_main"]
    assert (v["display_severity"], v["display_pct"]) == (severity, pct)


@pytest.mark.parametrize("pct, number", [(1, 10), (9, 10), (14, 10), (15, 20), (24, 20), (25, 25), (28, 25), (29, 25)])
def test_the_number_of_a_mild_segment(pct, number):
    """1-4% reads "~10%", as before: a segment that is not shown as normal never reads "~0%"."""
    v = study({"mid_rca": (pct, "not_flagged")})["segments"]["mid_rca"]
    assert (fr.rounded_pct(v, "mid_rca"), v["display_severity"]) == (number, "mild")
    assert line("mid_rca", seg(pct), "rca")["en"] == "mild disease, no significant stenosis"


def test_no_lesion_is_normal_as_before():
    preds = study({"mid_rca": (0, "not_flagged")})
    assert preds["segments"]["mid_rca"]["display_severity"] == "normal"
    got = next(x for x in preds["final_reading"]["lines"] if x["vessel"] == "rca")
    assert (got["en"], got["fr"], got["band"]) == ("no significant disease", "pas de maladie significative", "green")


def test_an_occluded_segment_reads_as_before():
    v = seg(100, "severe", occluded=True, occlusion_tag="CTO", calcif=True)
    assert line("mid_lcx", v, "lcx") == line("mid_lcx", v, "lcx", rules="fr3")
    assert line("mid_lcx", v, "lcx")["en"] == "mid LCx occluded (CTO, calcified)"
    assert fr.severity(v, "mid_lcx") == "occluded"


def test_the_number_never_crosses_a_limit_of_its_band():
    for g in fr.NAME_EN:
        limits = (1, 30, 45, 90, 100) if g == "left_main" else (1, 30, 50, 70, 90, 100)
        for pct in range(1, 100):
            v = seg(pct, state_of(g, pct))
            v["display_severity"] = fr.severity(v, g)
            low, high = max(x for x in limits if x <= pct), min(x for x in limits if x > pct)
            n = fr.rounded_pct(v, g)
            assert low <= n < high, (g, pct, n)
            assert abs(n - pct) <= 5 or pct < 5, (g, pct, n)


def test_mild_disease_is_still_summed_up_and_named_from_30():
    got = fr.final_reading({"segments": {"prox_rca": seg(29), "mid_rca": seg(42), "dist_rca": seg(0)}}, rules="fr8")["lines"][3]
    assert got["en"] == "mid RCA mild to moderate ~40%; mild disease elsewhere"
    assert got["fr"] == "CD moyenne légère à modérée ~40 % ; atteinte légère ailleurs"


# -- a lesion the model flags but shows below 70% (left main 45%) ----------------

@pytest.mark.parametrize("g, pct, en, fr_text, severity", [
    ("mid_lcx", 42, f"mid LCx mild to moderate ~40% ({FLAG_EN})", f"Cx moyenne légère à modérée ~40 % (signalée par le modèle, {FLAG_FR})", "mild_to_moderate"),
    ("mid_lcx", 23, f"mid LCx mild ~20% ({FLAG_EN})", f"Cx moyenne légère ~20 % (signalée par le modèle, {FLAG_FR})", "mild"),
    ("mid_lcx", 67, f"mid LCx moderate ~65% ({FLAG_EN})", f"Cx moyenne modérée ~65 % (signalée par le modèle, {FLAG_FR})", "moderate"),
    ("left_main", 44, f"left main mild to moderate ~40% ({FLAG_EN})", f"tronc commun léger à modéré ~40 % (signalé par le modèle, {FLAG_FR})", "mild_to_moderate"),
    ("D1", 0, f"D1 mild ~10% ({FLAG_EN})", f"D1 légère ~10 % (signalée par le modèle, {FLAG_FR})", "mild"),
])
def test_a_flagged_lesion_follows_its_percentage_and_keeps_a_flag(g, pct, en, fr_text, severity):
    preds = study({g: (pct, "possible")})
    v, reading = preds["segments"][g], preds["final_reading"]
    assert (v["display_severity"], v["display_state"], v["display_pct"]) == (severity, "possible", pct)
    assert en in reading["en"] and fr_text in reading["fr"] and "to severe" not in reading["en"]
    assert next(x for x in reading["lines"] if en in x["en"])["band"] == "yellow"
    diagnosis = SERVICE.diagnosis_text(preds)
    assert f" No severe segment. Flagged by the model, to verify (shown below 70%, left main 45%): {SEGMENT_NAMES[g]} ({en.split(' ~')[0].removeprefix(fr.NAME_EN[g] + ' ')}, {pct}%" in diagnosis


def test_the_flag_goes_after_the_lesion_tags_and_keeps_branches_apart():
    v = seg(42, "possible", calcif=True)
    assert line("mid_lcx", v, "lcx")["en"] == f"mid LCx mild to moderate ~40% (calcified; {FLAG_EN})"
    assert line("mid_lcx", v, "lcx")["fr"] == f"Cx moyenne légère à modérée ~40 % (calcifiée ; signalée par le modèle, {FLAG_FR})"
    both = fr.final_reading({"segments": {"D1": seg(41, "possible"), "D2": seg(42, "possible")}}, rules="fr8")["lines"][1]
    assert both["en"] == f"D1, D2 mild to moderate ~40% ({FLAG_EN})"
    assert both["fr"] == f"D1, D2 légères à modérées ~40 % (signalées par le modèle, {FLAG_FR})"
    one = fr.final_reading({"segments": {"D1": seg(41, "possible"), "D2": seg(42)}}, rules="fr8")["lines"][1]
    assert one["en"] == f"D1 mild to moderate ~40% ({FLAG_EN}), D2 mild to moderate ~40%"


# -- the diagnosis --------------------------------------------------------------

def test_the_headline_counts_severe_critical_occluded_and_left_main_from_45():
    preds = study({"left_main": (45, "severe"), "mid_lad": (72, "severe"), "prox_rca": (92, "severe"), "mid_lcx": (100, "severe")})
    text = SERVICE.diagnosis_text(preds)
    severe = re.search(r"Severe \(≥70%, left main ≥45%, or occluded\): ([^.]*)\.", text).group(1)
    assert set(severe.split(", ")) == {"Left main 45%", "Mid LAD 72%", "Proximal RCA 92%", "Mid LCx 100% (occluded)"}
    assert " No severe segment." in SERVICE.diagnosis_text(study({"left_main": (44, "not_flagged"), "mid_lad": (69, "not_flagged")}))


# -- every surface says the same -------------------------------------------------

def surfaces(html: str, g: str, lang: str) -> dict:
    """What each place of a report says of a segment: (word, number, colour)."""
    name = (SEGMENT_NAMES_FR if lang == "fr" else SEGMENT_NAMES)[g]
    clean = lambda x: unescape(x).replace("\u00a0", " ")
    schema = html.split('<svg class="schema"')[1].split("</svg>")[0]
    label = re.search(rf'<g class="lbl ([^"]*)"><title>{re.escape(name)}(?: :|:) ([^<]*)</title><rect[^>]*/><text[^>]*>([^<]*)', schema)
    row = re.search(rf'<tr title="[^"]*"><td>{re.escape(name)}(.*?)</td><td class="num">([^<]*)</td>'
                    r'<td class="cat"><span class="cat-chip ([^"]*)">([^<]*)<', html)
    detail = re.search(rf'<span class="sname">{re.escape(name)}(?:<span.*?)?</span><span class="pct ([^"]*)" title="([^";]*?) ?;', html)
    tip = re.search(r"(?:shown|affiché) (.*?)(?: \(([^)]*)\)|, ([^(;]*) \((?:flagged by the model, to verify|signalée? par le modèle, à vérifier)\)) ?;", clean(label.group(2)))
    return {"label_colour": label.group(1), "label": clean(label.group(3)), "tip": clean(label.group(2)), "tip_pct": tip.group(1),
            "tip_word": tip.group(2) or tip.group(3), "chips": row.group(1), "number": clean(row.group(2)), "colour": row.group(3), "word": row.group(4),
            "detail_colour": detail.group(1), "detail_word": detail.group(2)}


TEXT_COLOUR = {"normal": "sev-none", "mild": "sev-none", "mild_to_moderate": "sev-low", "moderate": "sev-mid",
               "severe": "sev-high", "critical": "sev-high", "occluded": "sev-high"}


@pytest.mark.parametrize("lang", ["en", "fr"])
@pytest.mark.parametrize("g, flagged", [("mid_rca", False), ("left_main", False), ("mid_rca", True), ("left_main", True)])
def test_every_surface_agrees_at_every_percentage(g, flagged, lang):
    """The hover text, the schema label, the table, the segment detail, the stored word and the line, at 0 to 100%."""
    start = 45 if g == "left_main" else 70
    sp = " " if lang == "fr" else ""
    code = lang == "fr"
    for pct in range(0, start if flagged else 101):
        preds = study({g: (pct, "possible" if flagged else state_of(g, pct))})
        v, severity = preds["segments"][g], preds["segments"][g]["display_severity"]
        vessel = next(x for x in preds["final_reading"]["lines"] if x["vessel"] == ("rca" if g == "mid_rca" else "left_main"))
        html = SERVICE.report_html(preds, lang)
        got, where = surfaces(html, g, lang), (g, pct, flagged, lang)
        assert severity in SEVERITIES, where
        assert v["display_state"] == ("possible" if flagged else state_of(g, pct)), where
        expected = ("occluded" if pct == 100 else "normal" if pct == 0 and not flagged else "mild" if pct < 30 else
                    "critical" if pct >= 90 else "severe" if pct >= start else "mild_to_moderate" if pct < 50 else "moderate")
        assert severity == expected, where
        word = {"normal": ("Normal", "Normal"), "mild": ("Mild", "Légère"), "mild_to_moderate": ("Mild to moderate", "Légère à modérée"),
                "moderate": ("Moderate", "Modérée"), "critical": ("Critical", "Critique"), "occluded": ("Occluded", "Occlus"),
                "severe": ("Severe", "Sévère")}[severity][code]
        assert got["word"] == word, (where, got)
        named = lambda text: text.lower().replace("léger ", "légère ").replace("modéré ", "modérée ") if flagged else text
        flag_text = " (signalée par le modèle, à vérifier)" if code else f" ({FLAG_EN})"
        assert named(got["tip_word"] + " ").strip() == (word.lower() if flagged else word), (where, got)
        assert named(got["detail_word"]).replace("(signalé ", "(signalée ") == (word.lower() + flag_text if flagged else word), (where, got)
        assert got["tip_pct"] == ("normal" if severity == "normal" else f"{pct}{sp}%"), (where, got)  # the exact %
        number = "0" if severity == "normal" else "100" if pct == 100 else f"~{fr.rounded_pct(v, g)}"
        assert got["number"] == f"{number}{sp}%", (where, got)
        band = "green" if severity == "normal" else "red" if severity in ("severe", "critical", "occluded") else "yellow"
        assert got["colour"].split()[0] == band and f"band-{band}" in got["label_colour"] and vessel["band"] == band, (where, got)
        assert ("possible" in got["colour"]) == ("possible" in got["label_colour"]) == flagged, (where, got)
        assert ((">Signalée<" if code else ">Flagged<") in got["chips"]) == flagged, (where, got)
        assert ((f" (signalé, affiché sous {start} %" if code else f" (flagged, shown below {start}%") in got["tip"]) == flagged, (where, got)
        assert ("; severe)" in got["tip"] or " ; sévère)" in got["tip"]) == (band == "red"), (where, got)
        if g == "left_main":  # the calibrated probability is that of a stenosis of 50% or more: its label does not follow the new limit
            assert ("probabilité ≥50 % :" if code else "chance ≥50%:") in html and "≥45 % :" not in html and "chance ≥45%" not in html, where
        assert got["detail_colour"] == TEXT_COLOUR[severity], (where, got)
        if severity == "normal":
            assert got["label"].endswith(" normal"), (where, got)
        elif severity == "occluded":
            assert f"100{sp}%" in got["label"], (where, got)
            assert vessel[lang].split(" (")[0].endswith("occluse" if code else "occluded") or g == "left_main", where
        else:
            assert got["label"].endswith(f"~{fr.rounded_pct(v, g)}{sp}%"), (where, got)
            if pct >= 30 or flagged:  # named on the line with the same word and number
                said = word.lower().replace("légère à modérée", "léger à modéré").replace("légère", "léger").replace("modérée", "modéré") if code and g == "left_main" else word.lower()
                flag = "" if not flagged else f" (signalé{'' if g == 'left_main' else 'e'} par le modèle, à vérifier)" if code else f" ({FLAG_EN})"
                assert vessel[lang].endswith(f"{said} {got['number']}{flag}"), (where, vessel[lang])
            else:
                assert vessel[lang] == ("atteinte légère, sans sténose significative" if code else "mild disease, no significant stenosis"), where
        headline = SERVICE.diagnosis_text(preds)
        assert ("No severe segment" not in headline) == (band == "red"), where
        assert ("Flagged by the model, to verify" in headline) == flagged and "Possible significant" not in headline, where


def test_the_words_of_the_rules_before_are_gone_from_the_report():
    preds = study({"left_main": (44, "not_flagged"), "prox_rca": (42, "possible"), "mid_rca": (68, "not_flagged"), "mid_lad": (92, "severe")})
    assert preds["final_reading"]["rules"] == "fr8"
    for lang in (None, "en", "fr"):
        body = " ".join(SERVICE.report_html(preds, lang).split("</style>")[1].split())
        for old in ("oderate to severe", "odérée à sévère", "ntermediate", "ntermédiaire", "30-49", "50-69", "fr5", "fr6", "ignificant ~", "ignificatif ~"):
            assert old not in body, (lang, old)
        assert "fr8" in body
        legend = body.split('<div class="legend">')[1].split("</div>")[0]
        assert ("critique" if lang == "fr" else "critical") in legend
        rules = "90–99 % critique" if lang == "fr" else "90–99% critical"
        assert rules in body


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_the_legend_names_the_yellow_range_without_the_name_of_a_band(lang):
    """One colour covers 1-69%, so its label must not be the name of one of the bands ("Légère à modérée" is 30-49%). The
    page has one legend, under the schema."""
    html = SERVICE.report_html(study({"mid_rca": (65, "not_flagged"), "left_main": (44, "not_flagged")}), lang)
    assert html.count('<div class="legend">') == 1
    label = re.search(r'<i class="sw band-yellow"></i>([^<]*)</span>', html).group(1)
    en, french = "Not severe: 1–69% (left main 1–44%)", "Non sévère : 1–69 % (tronc commun 1–44 %)"
    assert label == {None: f"{en} · {french}", "en": en, "fr": french}[lang]
    for words in fr.WORDS.values():
        for band in (words[0], *words[1]):
            if band not in ("severe", "sévère"):
                assert band not in label.lower(), band


# -- the left main from 45% ---------------------------------------------------------

def scored(estimate: float, prob: float, **kw) -> dict:
    """A left main as the container scores it: the model estimate and P(significant), everything else normal."""
    return _result(prob={"left_main": prob}, severity={"left_main": estimate}, **kw)


def test_a_left_main_at_45_to_49_is_severe_everywhere_from_the_score():
    """Without the severe display threshold the shown % is capped at 49: the state, the word and the headline still follow it."""
    for estimate, prob, flagged in ((32.0, 0.0001, False), (45.0, 0.01, False), (32.0, 0.1, True)):
        preds = scored(estimate, prob)
        v = preds["segments"]["left_main"]
        assert 45 <= v["display_pct"] <= 49 and v["significant"] is flagged
        assert (v["display_state"], v["display_severity"], v["display_category"]) == ("severe", "severe", "moderate")
        assert v["significant_threshold_pct"] == 50  # the meaning of prob_significant is unchanged
        line_ = preds["final_reading"]["lines"][0]
        assert (line_["en"], line_["fr"], line_["band"]) == ("left main severe ~50%", "tronc commun sévère ~50 %", "red")
        text = SERVICE.diagnosis_text(preds)
        assert f"Severe (≥70%, left main ≥45%, or occluded): Left main {v['display_pct']}%." in text
        assert "No severe segment" not in text and "ossible significant" not in text and "to verify" not in text
        assert predictions_of({"predictions": json.loads(json.dumps(preds))})


def test_a_flagged_left_main_is_possible_only_below_45():
    at_44, at_45 = study({"left_main": (44, "possible")}), study({"left_main": (45, "possible")})
    assert at_44["segments"]["left_main"]["display_state"] == "possible"
    assert f"left main mild to moderate ~40% ({FLAG_EN})" in at_44["final_reading"]["en"]
    v = at_45["segments"]["left_main"]
    assert (v["significant"], v["display_pct"], v["display_state"], v["display_severity"]) == (True, 45, "severe", "severe")
    assert at_45["final_reading"]["lines"][0]["en"] == "left main severe ~50%"


def test_the_rule_is_that_of_the_left_main_only():
    v = study({"mid_lad": (47, "possible"), "D1": (49, "not_flagged")})["segments"]
    assert [(v[g]["display_state"], v[g]["display_severity"]) for g in ("mid_lad", "D1")] == [
        ("possible", "mild_to_moderate"), ("not_flagged", "mild_to_moderate")]


def test_the_number_and_the_probabilities_are_those_of_the_score():
    preds, plain = scored(32.0, 0.1), _preds(prob={"left_main": 0.1}, severity={"left_main": 32.0})
    new, old = preds["segments"]["left_main"], plain["segments"]["left_main"]
    assert {k for k in new if new[k] != old.get(k)} == {"display_severity", "display_state"}


@pytest.mark.parametrize("state, reading", [("not_flagged", True), ("possible", True), ("severe", False)])
def test_the_stored_state_of_the_left_main_is_checked_under_its_rules(state, reading):
    preds = study({"left_main": (47, "not_flagged")})
    if reading:
        preds["segments"]["left_main"]["display_state"] = state
    else:  # without a final reading the states are those of 2.2.3: severe from 50%
        del preds["final_reading"]
        for v in preds["segments"].values():
            v.pop("display_severity", None)
    with pytest.raises(ResultError, match="left_main.display_state"):
        predictions_of({"predictions": preds})


@pytest.mark.parametrize("rules", ["fr1", "fr2", "fr3"])
def test_the_left_main_of_an_earlier_result_keeps_its_words(rules):
    preds = study({"left_main": (47, "not_flagged"), "mid_lad": (72, "severe")})
    for v in preds["segments"].values():
        v.pop("display_severity", None)
    preds["segments"]["left_main"]["display_state"] = "not_flagged"
    preds["final_reading"] = fr.final_reading(preds, rules=rules)
    preds = predictions_of({"predictions": preds})
    assert preds["final_reading"]["lines"][0]["en"] == "left main moderate ~50%"
    assert "Severe (≥70%, left main ≥50%, or occluded): Mid LAD 72%." in SERVICE.diagnosis_text(preds)
    html = SERVICE.report_html(preds, "en")
    assert "Severe: ≥70% (left main ≥50%) or occluded" in html and "45" not in html.split('<div class="legend">')[1].split("</div>")[0]


@pytest.mark.parametrize("lang, texts", [
    ("en", ("Severe ≥70% (left main ≥45%), critical ≥90% or occluded", "to verify: shown below 70% (left main 45%)",
            "the left main reads severe at 45–89%", "reported stenosis ≥70% (left main ≥50%)")),
    ("fr", ("Sévère ≥70 % (tronc commun ≥45 %), critique ≥90 % ou occlus", "à vérifier : affichée sous 70 % (tronc commun 45 %)",
            "le tronc commun se lit sévère à 45–89 %", "sténose rapportée ≥70 % (tronc commun ≥50 %)"))])
def test_the_legend_and_the_method_give_the_limit_of_the_left_main(lang, texts):
    body = " ".join(unescape(SERVICE.report_html(study({"left_main": (44, "possible")}), lang)).replace("\u00a0", " ").split())
    for text in texts:
        assert text in body, text
    for old in ("left main 50%)", "tronc commun 50 %)", "left main reads significant", "se lit significatif"):
        assert old not in body, old


# -- the stored fields ------------------------------------------------------------

def test_a_result_of_2_2_12():
    segs = study({"left_main": (44, "not_flagged"), "prox_rca": (29, "not_flagged"), "mid_rca": (47, "possible"),
                  "dist_rca": (68, "not_flagged"), "mid_lad": (92, "severe")})["segments"]
    names = ("left_main", "prox_rca", "mid_rca", "dist_rca", "mid_lad")
    assert [segs[g]["display_severity"] for g in names] == ["mild_to_moderate", "mild", "mild_to_moderate", "moderate", "critical"]
    # the bins of 1.4.0 stay for older readers
    assert [segs[g]["display_category"] for g in names] == ["moderate", "mild", "moderate", "intermediate", "severe"]
    assert "display_severity" not in segs["lvp"]


def test_the_stored_severity_is_checked():
    preds = study({"mid_rca": (47, "possible")})
    for change in ("mild", "critical", "possible", None):
        bad = json.loads(json.dumps(preds))
        if change:
            bad["segments"]["mid_rca"]["display_severity"] = change
        else:
            del bad["segments"]["mid_rca"]["display_severity"]
        with pytest.raises(ResultError, match="mid_rca.display_severity"):
            predictions_of({"predictions": bad})
    bare = json.loads(json.dumps(preds))  # the words need the reading that says which rules they follow
    del bare["final_reading"]
    with pytest.raises(ResultError, match="display_severity"):
        predictions_of({"predictions": bare})
    old = json.loads(json.dumps(preds))
    old["final_reading"] = fr.final_reading(old, rules="fr3")
    with pytest.raises(ResultError, match="display_severity"):
        predictions_of({"predictions": old})  # not a field of an fr3 result


@pytest.mark.parametrize("rules", ["fr4", "fr5", "fr6"])
def test_rules_that_were_never_deployed_are_refused(rules):
    """fr4 existed on a branch only; fr5 (2.2.9) and fr6 (2.2.10) were merged but never deployed, so no stored result has them."""
    assert rules not in fr.KNOWN_RULES
    preds = study({"mid_rca": (47, "not_flagged")})
    preds["final_reading"]["rules"] = rules
    with pytest.raises(ResultError, match="final_reading.rules"):
        predictions_of({"predictions": preds})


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
