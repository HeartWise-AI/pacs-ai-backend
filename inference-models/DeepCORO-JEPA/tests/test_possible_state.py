"""DeepCORO-JEPA 2.2.3 (display only): three drawing states and the calibrated chance >= 70%.

"Severe" (blue): shown >= 70% (left main >= 50%) or occluded. "Possible significant lesion · Lésion significative
possible" (amber): flagged significant but shown below that, with p_severe_calibrated shown as "chance ≥70%". Not
flagged: grey. The shown %, the flags, the probabilities and every threshold are those of cal2. The chance comes from
data/severe_chance_calibration.json (centred isotonic regression on the v19 validation export). Switch:
models/config.json Display.possible_state (on). Results stored before 2.2.3 keep the two-state drawing.
"""
from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import display_calibration as dc  # noqa: E402
import coronary_report  # noqa: E402
from logic import CustomPredictionService  # noqa: E402
from report_input import ResultError, predictions_of  # noqa: E402
from test_logic_units import GROUPS  # noqa: E402
from test_v19_outputs import SERVICE, V19_THRESHOLDS, _res  # noqa: E402

NEVER = ("D2", "dist_lcx", "om1", "bx")
TABLE = json.loads((ROOT / "data/severe_chance_calibration_v19.json").read_text(encoding="utf-8"))
SEVERE = json.loads((ROOT / "data/severe_display_thresholds_v19.json").read_text(encoding="utf-8"))["segments"]
# the v19 significant thresholds (balanced), so that flags and severe thresholds sit where they did in production
REAL = {**V19_THRESHOLDS, "values": {**V19_THRESHOLDS["values"],
                                     **{f"{g}_prob_significant": v["significant_threshold"] for g, v in SEVERE.items()}}}


def _preds(possible=True, anchor=True, **kw):
    return CustomPredictionService.postprocess(GROUPS, _res(**kw), n_videos=4, thresholds=REAL,
                                               model_version="v19", unsupported=("lvp",), severe_anchor=anchor,
                                               possible_state=possible)


def chance(g, p):
    return dc.p_severe_calibrated({"prob_significant": p}, g, "v19")


def test_the_table_is_a_validation_fit_for_every_displayed_segment():
    assert TABLE["version"] == "cir1" and TABLE["model_version"] == "v19" and "validation only" in TABLE["provenance"]["split"]
    assert set(TABLE["segments"]) == set(GROUPS) - {"lvp"}
    assert "Centred isotonic regression" in TABLE["method"]
    for g, v in TABLE["segments"].items():
        cf = v["cross_fitted"]
        assert 0 <= cf["ece_all"] < 0.02 and cf["brier"] < 0.11, g
    assert dc.chance_version("v19") == "cir1"
    assert dc.chance_version("v15") is None and chance("lvp", 0.5) is None


def test_the_sanity_anchors_of_the_validation_data():
    assert chance("prox_lad", 0.137) == pytest.approx(0.205, abs=0.03)
    assert chance("prox_lcx", 0.248) == pytest.approx(0.265, abs=0.03)
    assert chance("mid_lad", 0.758) == pytest.approx(0.78, abs=0.03)


@pytest.mark.parametrize("g", sorted(set(GROUPS) - {"lvp"}))
def test_the_chance_is_monotone_and_within_0_1(g):
    values = [chance(g, p / 1000) for p in range(0, 1001)]
    assert all(0 <= x <= 1 for x in values)
    assert all(b >= a for a, b in zip(values, values[1:]))


def test_states_follow_the_shown_pct_and_the_flag_and_change_nothing_else():
    prob = {"D2": 0.161133, "mid_lad": 0.9, "prox_lad": 0.15, "left_main": 0.3, "om1": 0.95}
    severity = {"D2": 15.1, "mid_lad": 30.0, "prox_lad": 25.0, "left_main": 5.0, "om1": 60.0}
    on, off = _preds(True, prob=prob, severity=severity), _preds(False, prob=prob, severity=severity)
    s = on["segments"]
    assert on["severe_chance_calibration"] == "cir1" and "severe_chance_calibration" not in off
    assert s["mid_lad"]["display_state"] == "severe" and s["mid_lad"]["display_pct"] >= 70
    assert s["left_main"]["display_state"] == "severe" and 50 <= s["left_main"]["display_pct"] < 70  # LM anchor 50
    assert s["D2"]["display_state"] == "possible" and s["D2"]["display_pct"] == 23  # the % is not raised
    assert s["om1"]["display_state"] == "possible" and s["om1"]["display_pct"] == 69  # never >= 70 for OM1
    assert s["prox_lad"]["display_state"] == "possible" and s["prox_lad"]["display_pct"] < 70
    assert s["dist_rca"]["display_state"] == "not_flagged" and "lvp" not in [g for g in s if "display_state" in s[g]]
    assert s["D2"]["p_severe_calibrated"] == chance("D2", 0.161133) and 0.1 < s["D2"]["p_severe_calibrated"] < 0.25
    for g in s:  # display only: everything else is the 2.2.2 output
        assert {k: v for k, v in s[g].items() if k not in ("display_state", "p_severe_calibrated")} == off["segments"][g]


def test_occluded_is_severe_and_needs_cal2():
    on = _preds(occluded={"mid_rca": 0.9}, prob={"mid_rca": 0.02})
    assert on["segments"]["mid_rca"]["display_category"] == "occluded" and on["segments"]["mid_rca"]["display_state"] == "severe"
    cal1 = _preds(True, anchor=False, prob={"D2": 0.9})
    assert "severe_chance_calibration" not in cal1 and "display_state" not in cal1["segments"]["D2"]


def test_the_switch_is_on_in_the_shipped_config():
    config = json.loads((ROOT / "models/config.json").read_text(encoding="utf-8"))
    assert config["Display"]["possible_state"] is True and config["Display"]["severe_anchor"] is True


@pytest.mark.parametrize("g", NEVER)
def test_segments_without_a_severe_threshold_are_possible_when_flagged(g):
    s = _preds(prob={g: 0.999}, severity={g: 80.0})["segments"][g]
    assert s["significant"] and s["display_state"] == "possible" and s["display_pct"] <= 69


def test_not_assessed_segments_lose_the_new_fields_too():
    preds = _preds(prob={"mid_rca": 0.9})
    views = {f"sop{i}": "Left Coronary" for i in range(3)}
    CustomPredictionService.apply_side_check(preds, views, list(views), None)
    assert "display_state" not in preds["segments"]["mid_rca"] and "p_severe_calibrated" not in preds["segments"]["mid_rca"]
    assert predictions_of({"predictions": json.loads(json.dumps(preds))})


def test_the_report_draws_three_states_with_the_chance_in_both_languages():
    preds = _preds(prob={"D2": 0.161133, "mid_lad": 0.9}, severity={"D2": 15.1, "mid_lad": 30.0})
    html = SERVICE.render_html(json.loads(json.dumps(SERVICE.public(preds))))
    c = round(preds["segments"]["D2"]["p_severe_calibrated"] * 100)
    assert '<g class="lbl possible">' in html and '<g class="lbl flag">' in html
    assert f"chance ≥70%: {c}%" in html and f"probabilité ≥70 % : {c} %" in html
    assert "Possible significant lesion · Lésion significative possible" in html
    assert '<span class="k">Severe · Sévère</span>' in html and "Significant stenosis flagged" not in html
    assert "Mid LAD (8" in html and f"Second diagonal (23%, chance ≥70%: {c}%)" in html
    assert 'class="seg is-possible"' in html and "Not flagged · Non signalé" in html
    assert ".lbl.possible rect" in html  # the possible-state CSS only on 2.2.3 results
    text = SERVICE.diagnosis_text(preds)
    assert text.startswith("Severe (shown ≥70%, left main ≥50%, or occluded): Mid LAD")
    assert f"Possible significant lesion" in text and f"Second diagonal (P 0.161, shown 23%, model estimate 15%, chance ≥70% {c}%)" in text


def test_left_main_chance_reads_50():
    preds = _preds(prob={"left_main": 0.1}, severity={"left_main": 5.0})
    assert preds["segments"]["left_main"]["display_state"] == "possible"
    html = SERVICE.render_html(preds)
    assert "chance ≥50%:" in html and "probabilité ≥50 % :" in html


def test_possible_labels_stay_inside_the_schema():
    preds = _preds(prob={g: 0.15 for g in GROUPS}, severity={g: 20.0 for g in GROUPS})
    segs = {g: v for g, v in preds["segments"].items() if g != "lvp"}
    svg = coronary_report.schema_svg(segs, {}, states={g: v["display_state"] for g, v in segs.items()})
    import re
    boxes = re.findall(r'<rect x="([\d.]+)" y="([\d.]+)" width="([\d.]+)" height="([\d.]+)"', svg)
    assert len(boxes) == 17
    for x, y, w, h in boxes:
        assert 0 <= float(x) and float(x) + float(w) <= coronary_report.VIEW_W
        assert 0 <= float(y) and float(y) + float(h) <= coronary_report.VIEW_H


def test_a_result_stored_before_2_2_3_keeps_the_two_state_report():
    preds = json.loads(json.dumps(_preds(False, prob={"D2": 0.161133}, severity={"D2": 15.1})))
    stored = predictions_of({"predictions": preds})
    html = SERVICE.render_html(stored)
    assert "Significant stenosis flagged" in html and "lbl possible" not in html and ".lbl.possible" not in html
    assert "Lésion significative possible" not in html and "chance ≥70%" not in html
    assert SERVICE.diagnosis_text(stored).startswith("Flagged for possible significant stenosis")
    # byte for byte the 2.2.2 drawing: the same result with the switch off renders identically
    assert html == SERVICE.render_html(json.loads(json.dumps(_preds(False, prob={"D2": 0.161133}, severity={"D2": 15.1}))))


def test_stored_states_are_checked():
    preds = json.loads(json.dumps(_preds(prob={"D2": 0.161133, "mid_lad": 0.9}, severity={"D2": 15.1, "mid_lad": 30.0})))
    assert predictions_of({"predictions": preds})
    for g, key, value in (("D2", "display_state", "severe"), ("mid_lad", "display_state", "possible"),
                          ("D2", "display_state", "maybe"), ("D2", "p_severe_calibrated", 1.5)):
        bad = json.loads(json.dumps(preds))
        bad["segments"][g][key] = value
        with pytest.raises(ResultError, match=f"{g}.{key}"):
            predictions_of({"predictions": bad})
    bad = json.loads(json.dumps(preds))
    bad["severe_chance_calibration"] = "cir9"
    with pytest.raises(ResultError, match="severe_chance_calibration"):
        predictions_of({"predictions": bad})
    bad = json.loads(json.dumps(preds))
    del bad["severe_chance_calibration"]
    with pytest.raises(ResultError, match="need predictions.severe_chance_calibration"):
        predictions_of({"predictions": bad})
