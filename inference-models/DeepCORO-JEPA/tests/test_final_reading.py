"""DeepCORO-JEPA 2.2.4 (display only): the final reading and the compact report.

`predictions.final_reading` is written by fixed rules (final_reading.py, fr1) from the stored display fields; the
report puts it first, colours the schema and the table green / yellow / red and collapses the technical detail.
Results stored before 2.2.4 render byte for byte as 2.2.3 drew them.
"""
from __future__ import annotations

import json
import re
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import final_reading as fr  # noqa: E402
from logic import CustomPredictionService  # noqa: E402
from report_input import ResultError, predictions_of  # noqa: E402
from test_possible_state import _preds  # noqa: E402
from test_v19_outputs import SERVICE  # noqa: E402

FIXTURES = ROOT / "tests" / "fixtures"
DOM = {"call": "right", "method": "majority", "left_votes": 1, "right_votes": 4, "video_count": 5,
       "mean_left_probability": 0.2, "source": "test"}


def seg(pct, state="not_flagged", **kw):
    v = {"display_pct": pct, "display_category": "occluded" if kw.get("occluded") else "normal", "display_state": state,
         "significant": state == "possible", **kw}
    return v


def _result(**kw):
    preds = _preds(**kw)
    preds["coronary_dominance"] = dict(DOM)
    CustomPredictionService.add_final_reading(preds, enabled=True)
    return json.loads(json.dumps(SERVICE.public(preds)))


@pytest.mark.parametrize("v, g, key", [
    (seg(100, "severe", occluded=True), "mid_lcx", "occluded"),
    (seg(93, "severe"), "mid_lad", "critical"),
    (seg(55, "severe"), "left_main", "significant"),
    (seg(78, "severe"), "mid_lad", "severe"),
    (seg(42, "possible"), "prox_lcx", "moderate_severe"),
    (seg(23, "possible"), "D2", "mild_moderate"),
    (seg(41), "prox_rca", "moderate"),
    (seg(60), "prox_rca", "intermediate"),
    (seg(27), "prox_rca", "mild"),
    (seg(0), "prox_rca", "normal"),
])
def test_each_segment_gets_the_phrase_of_its_shown_pct_and_state(v, g, key):
    assert fr.phrase_key(v, g) == key


@pytest.mark.parametrize("pct, out", [(1, 10), (14, 10), (15, 20), (24, 20), (25, 30), (42, 40), (89, 90), (99, 90)])
def test_percentages_round_to_the_nearest_10(pct, out):
    assert fr.rounded(pct) == out


@pytest.mark.parametrize("v, band", [(seg(0), "green"), (seg(12), "yellow"), (seg(23, "possible"), "yellow"),
                                     (seg(65), "yellow"), (seg(72, "severe"), "red"),
                                     (seg(100, "severe", occluded=True), "red")])
def test_colour_bands(v, band):
    assert fr.band(v, "mid_lad") == band


def test_lesions_read_proximal_to_distal_and_branches_merge():
    segs = {"prox_lcx": seg(42, "possible"), "mid_lcx": seg(100, "severe", occluded=True, occlusion_tag="CTO", calcif=True),
            "dist_lcx": seg(0), "om1": seg(0), "om2": seg(12), "bx": seg(0),
            "prox_lad": seg(0), "mid_lad": seg(93, "severe"), "dist_lad": seg(0), "D1": seg(23, "possible"),
            "D2": seg(21, "possible")}
    en, fr_text, band = fr.vessel_line(segs, *fr.VESSELS[2][3:], set())
    assert en == "prox LCx moderate to severe ~40%, then mid LCx occluded (CTO, calcified); mild disease elsewhere"
    assert fr_text == "Cx proximale modérée à sévère ~40 %, puis Cx moyenne occluse (CTO, calcifiée) ; atteinte légère ailleurs"
    assert band == "red"
    en, fr_text, _ = fr.vessel_line(segs, *fr.VESSELS[1][3:], set())
    assert en == "mid LAD critical ~90%; D1, D2 mild to moderate ~20%"
    assert fr_text == "IVA moyenne critique ~90 % ; D1, D2 légères à modérées ~20 %"


def test_quiet_and_not_imaged_vessels():
    assert fr.vessel_line({"left_main": seg(0)}, ("left_main",), (), set(), True)[:2] == (
        "no significant disease", "pas de maladie significative")
    assert fr.vessel_line({"prox_rca": seg(12)}, ("prox_rca",), (), set())[0] == "mild disease, no significant stenosis"
    assert fr.vessel_line({}, ("prox_rca", "mid_rca"), (), {"prox_rca", "mid_rca"})[:2] == ("not imaged", "non imagée")


def test_the_final_reading_has_no_probability_and_quotes_the_dominance():
    preds = _result(prob={"mid_lad": 0.9, "D2": 0.161133}, severity={"mid_lad": 40.0, "D2": 15.1})
    reading = preds["final_reading"]
    assert reading["rules"] == "fr9" and [x["vessel"] for x in reading["lines"]] == ["left_main", "lad", "lcx", "rca", "dominance"]
    assert "Dominance: right (angiogram classifier, 4 of 5 runs)." in reading["en"]
    assert "Dominance : droite (classificateur d'angiographie, 4 injections sur 5)." in reading["fr"]
    assert "LAD: mid LAD " in reading["en"] and "D2 mild ~20%." in reading["en"] and "to verify" not in reading["en"]
    for text in (x[lang] for x in reading["lines"] for lang in ("en", "fr")):  # the physiology statement gives one
        assert "P " not in text and "P(" not in text and "chance" not in text and "probabilit" not in text and "≥" not in text
    # the chat keys are unchanged
    s = preds["segments"]["D2"]
    assert {"display_pct", "display_category", "display_state", "p_severe_calibrated"} <= set(s)


def test_left_dominance_moves_pda_and_pl_to_the_lcx_line():
    preds = _preds(prob={"pda": 0.2}, severity={"pda": 15.0})
    preds["coronary_dominance"] = {**DOM, "call": "left", "left_votes": 4, "right_votes": 1}
    reading = fr.final_reading(preds)
    lcx, rca = reading["lines"][2], reading["lines"][3]
    assert "PDA" in lcx["en"] and "PDA" not in rca["en"]


def test_a_not_imaged_side_reads_not_imaged():
    preds = _preds(prob={"mid_rca": 0.9})
    views = {f"sop{i}": "Left Coronary" for i in range(3)}
    CustomPredictionService.apply_side_check(preds, views, list(views), None)
    CustomPredictionService.add_final_reading(preds, enabled=True)
    assert "RCA: not imaged." in preds["final_reading"]["en"]
    assert predictions_of({"predictions": json.loads(json.dumps(preds))})


PHYS = {"ffr": 0.756, "ifr": 0.823, "ffr_abnormal": True, "ifr_abnormal": True, "region": ["prox_lad", "mid_lad"],
        "region_label": "proximal and mid LAD"}


def _reading(segments, phys, rules="fr2"):
    return fr.final_reading({"segments": segments, "lad_physiology": phys}, rules=rules)["lines"][1]


def test_an_abnormal_predicted_ffr_or_ifr_reads_severe_on_the_lad_line():
    mild = {"prox_lad": seg(22), "mid_lad": seg(27)}
    line = _reading(mild, PHYS)
    assert line["en"] == "severe by predicted FFR and iFR (prox and mid LAD); mild disease, no significant stenosis"
    assert line["fr"] == ("sévère selon la FFR et l'iFR prédites (IVA proximale et moyenne) ; "
                          "atteinte légère, sans sténose significative")
    assert line["band"] == "red"
    only_ffr = _reading(mild, {**PHYS, "ifr_abnormal": False})
    assert only_ffr["en"].startswith("severe by predicted FFR (prox") and only_ffr["fr"].startswith("sévère selon la FFR prédite (")
    only_ifr = _reading(mild, {**PHYS, "ffr_abnormal": False})
    assert only_ifr["en"].startswith("severe by predicted iFR (") and only_ifr["fr"].startswith("sévère selon l'iFR prédite (")
    severe = _reading({"mid_lad": seg(93, "severe", calcif=True), "dist_lad": seg(23, "possible")}, PHYS)
    assert severe["en"] == ("severe by predicted FFR and iFR (prox and mid LAD); mid LAD critical ~90% (calcified), "
                            "then dist LAD mild to moderate ~20%")
    for text in (line["en"], line["fr"], severe["en"]):
        assert "0.7" not in text and "0.8" not in text  # no value printed


def test_a_normal_or_unassessed_physiology_leaves_the_lad_line_alone():
    mild = {"prox_lad": seg(22), "mid_lad": seg(27)}
    base = _reading(mild, None)
    assert base["en"] == "mild disease, no significant stenosis" and base["band"] == "yellow"
    assert _reading(mild, {**PHYS, "ffr_abnormal": False, "ifr_abnormal": False}) == base
    assert _reading(mild, {**PHYS, "assessed": False}) == base
    assert _reading(mild, PHYS, rules="fr1") == base  # 2.2.4 results keep their text


def test_fr3_gives_the_values_and_the_probability_abnormal():
    phys = {**PHYS, "ffr_abnormal_prob": 0.721743, "ifr_abnormal_prob": 0.935347}
    line = _reading({"mid_lad": seg(93, "severe")}, phys, rules="fr3")
    assert line["en"] == ("severe by predicted FFR 0.76 and iFR 0.82 (prox and mid LAD; probability abnormal ~70% and ~90%); "
                          "mid LAD critical ~90%")
    assert line["fr"] == ("sévère selon la FFR prédite 0,76 et l'iFR prédite 0,82 (IVA proximale et moyenne ; "
                          "probabilité anormale ~70 % et ~90 %) ; IVA moyenne critique ~90 %")
    only = _reading({"mid_lad": seg(27)}, {**phys, "ffr_abnormal": False}, rules="fr3")
    assert only["en"].startswith("severe by predicted iFR 0.82 (prox and mid LAD; probability abnormal ~90%); ")
    assert _reading({"mid_lad": seg(27)}, phys, rules="fr2")["en"].startswith("severe by predicted FFR and iFR (prox")
    other = fr.final_reading({"segments": {"prox_rca": seg(78, "severe")}, "lad_physiology": PHYS})["lines"]
    assert [x["en"] for x in other if x["vessel"] == "rca"] == ["prox RCA severe ~80%"]


def test_a_stored_fr1_reading_still_validates():
    preds = _result(prob={"mid_lad": 0.9})
    stored = json.loads(json.dumps(preds))
    for v in stored["segments"].values():
        v.pop("display_severity", None)  # 2.2.10
    stored["final_reading"] = fr.final_reading(stored, rules="fr1")
    assert predictions_of({"predictions": stored})["final_reading"]["rules"] == "fr1"
    stored["final_reading"]["rules"] = "fr10"
    with pytest.raises(ResultError, match="final_reading.rules"):
        predictions_of({"predictions": stored})


def test_the_switch_and_the_states_are_both_needed():
    preds = _preds()
    CustomPredictionService.add_final_reading(preds, enabled=False)
    assert "final_reading" not in preds
    preds = _preds(False)
    CustomPredictionService.add_final_reading(preds, enabled=True)
    assert "final_reading" not in preds
    config = json.loads((ROOT / "models/config.json").read_text(encoding="utf-8"))
    assert config["Display"]["final_reading"] is True


def test_the_compact_report():
    preds = predictions_of({"predictions": _result(prob={"mid_lad": 0.9, "D2": 0.161133, "mid_rca": 0.95},
                                                   severity={"mid_lad": 40.0, "D2": 15.1, "mid_rca": 45.0})})
    html = SERVICE.report_html(preds)
    assert html.index("Final reading · Lecture finale") < html.index("Schéma coronaire") < html.index("<h2>Segments</h2>")
    assert '<details class="method" id="method"><summary>Method details · Détails de la méthode</summary>' in html
    assert "severe display threshold" in html.split("<details")[1] and "severe display threshold" not in html.split("<details")[0]
    assert '<g class="lbl band-red">' in html and '<g class="lbl band-yellow possible">' in html
    assert '<g class="lbl band-green">' in html and '<g class="lbl flag">' not in html
    labels = re.findall(r'<g class="lbl[^"]*">.*?</g>', html)
    assert labels and not any("chance" in x.split("</title>")[1] or ">P " in x for x in labels)
    assert "chance ≥70%" in html  # still in the hover text and the collapsed section
    head = html.split("<details")[0]
    assert "P(significant)" not in head.split("<svg")[0] and "Dashed outline: stenosis shown below 70% (left main 45%) with P(significant) above its threshold" in head and "Possible significant lesion" not in head
    assert "Mid RCA" in head and "Severe · Sévère" in head and "Mild · Légère" in head and ">Flagged</span>" not in head
    assert SERVICE.diagnosis_text(preds).startswith("Final reading: Left main: no significant disease.")
    assert SERVICE.recommendations(preds)["en"].startswith("Research model, not for clinical decisions.")


def test_a_stored_final_reading_is_checked():
    preds = _result(prob={"mid_lad": 0.9})
    bad = json.loads(json.dumps(preds))
    bad["final_reading"]["en"] = bad["final_reading"]["en"].replace("severe", "normal")
    with pytest.raises(ResultError, match="predictions.final_reading"):
        predictions_of({"predictions": bad})
    bad = json.loads(json.dumps(preds))
    bad["final_reading"]["rules"] = "fr10"
    with pytest.raises(ResultError, match="final_reading.rules"):
        predictions_of({"predictions": bad})
    bad = json.loads(json.dumps(preds))
    del bad["severe_chance_calibration"]
    for g in bad["segments"].values():
        g.pop("display_state", None), g.pop("p_severe_calibrated", None)
    with pytest.raises(ResultError, match="needs predictions.severe_chance_calibration"):
        predictions_of({"predictions": bad})


def test_a_2_2_3_result_renders_byte_for_byte_as_2_2_3_drew_it():
    stored = json.loads((FIXTURES / "stored_v19_2.2.3_response.json").read_text(encoding="utf-8"))
    report = (FIXTURES / "stored_v19_2.2.3_report.html").read_text(encoding="utf-8").rstrip("\n")
    preds = predictions_of(stored)
    assert "final_reading" not in preds
    assert SERVICE.report_html(preds) == report
    assert SERVICE.diagnosis_text(preds) == stored["diagnosis"]
    assert SERVICE.recommendations(preds) == stored["modelRecommendations"]


def test_the_image_copies_every_python_module_the_service_imports():
    copied = set(re.findall(r"^COPY (\S+\.py) \.$", (ROOT / "Dockerfile").read_text(encoding="utf-8"), re.M))
    modules = {p.name for p in ROOT.glob("*.py")}
    assert modules <= copied, sorted(modules - copied)


def test_an_abnormal_ffr_is_drawn_on_the_schema_and_a_normal_one_is_not():
    preds = _result(prob={"mid_lad": 0.9}, severity={"mid_lad": 45.0})
    preds["lad_physiology"].update({"ffr_abnormal": True, "ifr_abnormal": True, "region": ["prox_lad", "mid_lad"],
                                    "region_label": "proximal and mid LAD"})
    preds.pop("final_reading")
    CustomPredictionService.add_final_reading(preds, enabled=True)
    html = SERVICE.report_html(predictions_of({"predictions": preds}))
    assert html.count('class="phys-halo"') == 2 and re.search(r"FFR \d\.\d\d · iFR \d\.\d\d</text><text [^>]*>abnormal \(predicted\)</text>", html)
    assert "Predicted FFR/iFR abnormal · FFR/iFR prédite anormale" in html
    preds["lad_physiology"].update({"ffr_abnormal": False, "ifr_abnormal": False})
    preds.pop("final_reading")
    CustomPredictionService.add_final_reading(preds, enabled=True)
    html = SERVICE.report_html(predictions_of({"predictions": preds}))
    assert 'class="phys-halo"' not in html and "phys-tag" not in html.split("</style>")[1]


def test_fr3_rounds_every_shown_stenosis_to_the_nearest_10():
    assert [fr.rounded_text(seg(p), "mid_rca") for p in (0, 4, 22, 65, 78, 93)] == ["0%", "~10%", "~20%", "~70%", "~80%", "~90%"]
    assert fr.rounded_text(seg(100, "severe", occluded=True), "mid_rca") == "100%"
    preds = _result(prob={"mid_lad": 0.9, "D2": 0.161133}, severity={"mid_lad": 40.0, "D2": 15.1})
    for v in preds["segments"].values():
        v.pop("display_severity", None)  # 2.2.10
    preds["final_reading"] = fr.final_reading(preds, rules="fr3")
    html = SERVICE.report_html(predictions_of({"predictions": preds}))
    schema = html.split('<svg class="schema"')[1].split("</svg>")[0]
    table = html.split('<table class="ctable">')[1].split("</table>")[0]
    import re as _re
    for part in (schema, table):
        shown = _re.findall(r">(?:[^<>]* )?(~?\d+)%<", part)
        assert shown and all(x.startswith("~") or x in ("0", "100") for x in shown), shown
        assert all(int(x.lstrip("~")) % 10 == 0 for x in shown)
