"""DeepCORO-JEPA 2.2.2, display calibration cal2 (display only): >= 70% (left main >= 50%) only above a per-segment
severe display threshold (data/severe_display_thresholds_v19.json, option "PPV >= 50% where reachable"; null for D2,
distal LCx, OM1 and ramus). Above it: A + round((99 - A) * s), s the logit distance from the severe threshold to 0.99,
never below the mapped value, at most 99. Otherwise the regression-mapped % and category, at most A - 1, a flagged
segment never shown as normal. Occluded keeps 100%. Switch: models/config.json Display.severe_anchor (on). Stored
results keep the values they were returned with.
"""
from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import display_calibration as dc  # noqa: E402
from logic import CustomPredictionService  # noqa: E402
from report_input import ResultError, predictions_of  # noqa: E402
from test_logic_units import GROUPS  # noqa: E402
from test_v19_outputs import SERVICE, V19_THRESHOLDS, _res  # noqa: E402

NEVER = ("D2", "dist_lcx", "om1", "bx")
TABLE = json.loads((ROOT / "data/severe_display_thresholds_v19.json").read_text(encoding="utf-8"))


def seg(est, p, t=0.05, **kw):
    return {"stenosis_pct": est, "prob_significant": p, "prob_threshold": t, "significant": p > t, **kw}


def show(v, g):
    return dc.display_pct(v, "v19", g, anchor=True), dc.display_category(v, "v19", g, anchor=True)


def _preds(anchor=None, **kw):
    return CustomPredictionService.postprocess(GROUPS, _res(**kw), n_videos=4, thresholds=V19_THRESHOLDS,
                                               model_version="v19", unsupported=("lvp",), severe_anchor=anchor)


def test_the_table_is_the_approved_ppv50_option():
    assert TABLE["version"] == "ppv50-1" and TABLE["model_version"] == "v19" and "validation only" in TABLE["provenance"]["split"]
    assert set(TABLE["segments"]) == set(GROUPS) - {"lvp"}
    assert [g for g, v in TABLE["segments"].items() if v["severe_threshold"] is None] == list(NEVER)
    assert dc.severe_threshold("mid_lad", "v19") == pytest.approx(0.1982421865)
    assert dc.severe_threshold("lvp", "v19") is None


def test_the_reported_second_diagonal_keeps_its_mild_23_percent():
    d2 = seg(15.1, 0.161133, 0.0786)  # flagged, but D2 has no severe display threshold
    assert d2["significant"] and show(d2, "D2") == (23, "mild")
    assert show(seg(30.0, 0.99, 0.0786), "D2") == (43, "moderate")  # never >= 70, whatever P
    assert show(seg(60.0, 0.99, 0.0786), "D2") == (69, "intermediate")


@pytest.mark.parametrize("g", NEVER)
def test_segments_without_a_severe_threshold_never_show_the_anchor(g):
    for p in (0.2, 0.6, 0.95, 0.999):
        pct, cat = show(seg(80.0, p), g)
        assert pct <= 69 and cat != "severe"


def test_above_the_severe_threshold_the_shown_pct_is_70_to_99_and_below_it_capped_at_69():
    t = dc.severe_threshold("mid_lad", "v19")
    assert show(seg(15.0, t + 1e-6), "mid_lad") == (70, "severe")
    assert show(seg(15.0, 0.99), "mid_lad") == (99, "severe")
    flagged_not_severe = seg(15.0, t - 0.01, 0.05)
    assert flagged_not_severe["significant"] and show(flagged_not_severe, "mid_lad") == (23, "mild")
    assert show(seg(60.0, 0.01), "mid_lad") == (69, "intermediate")  # mapped 79, capped
    assert show(seg(90.0, t + 1e-6), "mid_lad")[0] == 94  # never below the mapped value (94)
    assert show(seg(100.0, 0.5), "mid_lad")[0] == 99  # 100 only when occluded
    assert show(seg(40.0, 0.9, occluded=True), "mid_lad") == (100, "occluded")


def test_mild_and_moderate_keep_their_mapped_pct_and_flagged_is_never_normal():
    assert show(seg(5.0, 0.01), "prox_rca") == (0, "normal")
    assert show(seg(20.0, 0.01), "prox_rca") == (27, "mild")
    assert show(seg(30.0, 0.01), "prox_rca") == (43, "moderate")
    assert show(seg(5.0, 0.1, 0.05), "prox_rca") == (20, "mild")  # flagged, below the severe threshold, estimate 5%


def test_left_main_anchors_at_50_and_caps_at_49():
    t = dc.severe_threshold("left_main", "v19")
    assert show(seg(5.0, t + 1e-6), "left_main") == (50, "intermediate")
    assert show(seg(5.0, 0.99), "left_main") == (99, "severe")
    assert show(seg(45.0, 0.01), "left_main") == (49, "moderate")


@pytest.mark.parametrize("g", ["left_main", "mid_lad", "om2", "D2"])
def test_the_shown_pct_is_monotone_in_the_probability(g):
    shown = [show(seg(15.1, p / 1000), g)[0] for p in range(1, 1000)]
    assert all(b >= x for x, b in zip(shown, shown[1:]))
    a, t = (50 if g == "left_main" else 70), dc.severe_threshold(g, "v19")
    for p, x in zip(range(1, 1000), shown):
        assert (x >= a) == (t is not None and p / 1000 > t)


def test_the_switch_is_on_in_the_shipped_config_and_off_gives_cal1():
    config = json.loads((ROOT / "models/config.json").read_text(encoding="utf-8"))
    assert config["Display"]["severe_anchor"] is True
    on = _preds(True, severity={"D2": 15.1, "mid_lad": 60.0}, prob={"D2": 0.9, "mid_lad": 0.001})
    off = _preds(False, severity={"D2": 15.1, "mid_lad": 60.0}, prob={"D2": 0.9, "mid_lad": 0.001})
    assert (on["display_calibration"], on["severe_display_thresholds"]) == ("cal2", "ppv50-1")
    assert "display_calibration" not in off and "severe_display_thresholds" not in off
    assert on["segments"]["mid_lad"]["display_pct"] == 69 and off["segments"]["mid_lad"]["display_pct"] == 79
    assert on["segments"]["D2"]["display_pct"] == off["segments"]["D2"]["display_pct"] == 23
    assert {k: v for k, v in on["segments"]["D2"].items() if not k.startswith("display")} == \
        {k: v for k, v in off["segments"]["D2"].items() if not k.startswith("display")}  # display only


def test_new_results_render_cal2_with_the_legend_and_validate():
    preds = _preds(True, severity={"mid_lad": 30.0}, prob={"mid_lad": 0.9})
    html = SERVICE.render_html(preds)
    assert "DeepCORO-JEPA v19-cal2</h1>" in html and "Mid LAD 8" in html
    assert ("≥70% is shown only when the model&#x27;s probability is above a per-segment threshold set so that at "
            "least half of such displays were ≥70% on validation; D2, OM1, distal LCx and ramus are never shown ≥70%.") in html
    assert predictions_of({"predictions": json.loads(json.dumps(SERVICE.public(preds)))})


def test_a_result_stored_before_2_2_2_keeps_its_display_values_header_and_note():
    preds = _preds(False, severity={"D2": 15.1, "mid_lad": 60.0}, prob={"D2": 0.161133, "mid_lad": 0.01})
    stored = predictions_of({"predictions": json.loads(json.dumps(preds))})
    assert stored["segments"]["mid_lad"]["display_pct"] == 79
    html = SERVICE.render_html(stored)
    assert "DeepCORO-JEPA v19-cal1</h1>" in html and "Mid LAD 79%" in html and "never shown ≥70%" not in html
    assert CustomPredictionService.report_model_version(stored) == "v19-cal1"


def test_stored_cal2_results_are_checked_against_the_severe_thresholds():
    preds = json.loads(json.dumps(_preds(True, severity={"mid_lad": 15.0}, prob={"mid_lad": 0.9})))
    assert predictions_of({"predictions": preds})
    for g, pct, cat in (("mid_lad", 23, "mild"), ("prox_lad", 75, "severe")):
        bad = json.loads(json.dumps(preds))
        bad["segments"][g].update(display_pct=pct, display_category=cat)
        with pytest.raises(ResultError, match=f"{g}.display_pct"):
            predictions_of({"predictions": bad})
    for key, value in (("display_calibration", "cal9"), ("severe_display_thresholds", "other")):
        bad = json.loads(json.dumps(preds))
        bad[key] = value
        with pytest.raises(ResultError, match=key):
            predictions_of({"predictions": bad})


def test_the_v15_and_v13_mappings_have_no_anchor():
    for version in ("v15", "v13"):
        assert not dc.anchored(version, "cal1")
        with pytest.raises(ValueError):
            dc.display_pct(seg(5.0, 0.9), version, "D2", anchor=True)
