"""Angiogram AI values computed from stored upstream results (CathEF-CLIP, DeepRV-CLIP, DeepCORO-JEPA)."""
from __future__ import annotations

import base64
import copy
import json
import math
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import logic  # noqa: E402
import upstream  # noqa: E402
from ventricai_validate import spec  # noqa: E402
from test_predict_and_report import FakeModel, client, form, served, _predict  # noqa: E402,F401

pytestmark = pytest.mark.skipif(logic.STAGE != "pre", reason="angiogram model only")


def jepa_result(prob=0.01, calcif=0.002, cto=(), thrombus=(), n_videos=6, drop=None, significant=(), calcified=(),
                severe=(), possible=()):
    segs = {}
    for s in spec.VESSELS:
        segs[s] = {"prob_significant": prob, "calcif_prob": calcif, "cto": s in cto, "thrombus": s in thrombus,
                   "occluded": False, "significant": s in significant, "calcif": s in calcified,
                   "display_state": "severe" if s in severe else "possible" if s in possible else "not_flagged"}
    if drop:
        segs.pop(drop)
    return {"diagnosis": "x", "predictions": {"n_videos": n_videos, "segments": segs}}


def upstream_results(**over):
    res = {
        "cathef": {"modelId": "CathEF_CLIP", "modelVersion": "1.0.4", "jobId": "job-c",
                   "completedAt": "2026-12-14T07:56:22-05:00",
                   "result": {"predictions": {"LVEF": {"value": 54.2, "unit": "%"}}}},
        "deeprv": {"modelId": "DeepRV_CLIP", "modelVersion": "1.0.3", "jobId": "job-r",
                   "completedAt": "2026-12-14T07:56:19-05:00",
                   "result": {"predictions": {"abnormalRV": {"probability": 0.058}}}},
        "jepa": {"modelId": "DeepCORO_JEPA", "modelVersion": "2.2.6", "jobId": "job-j",
                 "completedAt": "2026-12-14T07:58:15-05:00", "result": jepa_result()},
    }
    res.update(over)
    return res


def test_model_info_declares_the_whitelist():
    info = json.loads((ROOT / "data" / "model_info.json").read_text())
    assert info["upstreamInputs"] == upstream.model_info_entry()
    ids = {m for r in info["upstreamInputs"]["roles"] for m in r["modelIds"]}
    assert ids == {"CathEF_CLIP", "DeepRV_CLIP", "DeepCORO_JEPA"}
    fields = {f for r in info["upstreamInputs"]["roles"] for f in r["fields"]}
    assert fields == {f for f in logic.form_fields() if f.startswith("ai_")}


def test_values_follow_the_v11_definitions():
    cols, sources, warnings, counts = upstream.derive(upstream_results(
        jepa={**upstream_results()["jepa"], "result": jepa_result(cto=("om1",), thrombus=("dist_rca",))}))
    assert warnings == []
    assert cols["ai_lvef_pct_aki"] == cols["ai_lvef_pct_macehf"] == 54.2
    assert cols["ai_rv_abnormal_prob"] == 0.058
    assert cols["ai_stenosis_burden"] == pytest.approx(17 * 0.01)            # lvp excluded
    assert cols["ai_calcif_burden_aki"] == pytest.approx(15 * 0.002)         # thresholds_v8 heads
    assert cols["ai_calcif_burden_macehf"] == pytest.approx(13 * 0.002)      # thresholds_v7 heads
    # om1 is an occlusion head and dist_rca a thrombus head of the AKI rules only (thresholds_v8 vs v7)
    assert (cols["ai_occlusion_any_aki"], cols["ai_occlusion_any_macehf"]) == (1.0, 0.0)
    assert (cols["ai_thrombus_any_aki"], cols["ai_thrombus_any_macehf"]) == (1.0, 0.0)
    assert sources["jepa"]["jobId"] == "job-j"
    assert counts == {"stenosis_severe": 0, "stenosis_possible": 0, "calcif_segments_aki": 0, "calcif_segments_macehf": 0}


def test_segment_counts_use_jepa_calls():
    _, _, _, counts = upstream.derive({"jepa": {**upstream_results()["jepa"], "result": jepa_result(
        significant=("mid_lad", "prox_rca", "lvp", "om1"), severe=("mid_lad", "lvp"), possible=("prox_rca", "om1"),
        calcified=("mid_lad", "prox_rca"))}})
    # JEPA's report states, not its raw significant flag; lvp is not one of the 17 stenosis segments
    assert (counts["stenosis_severe"], counts["stenosis_possible"]) == (1, 2)
    assert counts["calcif_segments_aki"] == 2
    # an older JEPA result without the calls: no count, the burden is still used
    old = jepa_result()
    for seg in old["predictions"]["segments"].values():
        del seg["significant"], seg["calcif"], seg["display_state"]
    cols, _, _, counts = upstream.derive({"jepa": {**upstream_results()["jepa"], "result": old}})
    assert counts == {} and cols["ai_stenosis_burden"] == pytest.approx(0.17)
    # no count without the burden it belongs to
    _, _, _, counts = upstream.derive({"jepa": {**upstream_results()["jepa"], "result": jepa_result(n_videos=0)}})
    assert counts == {}


def test_a_run_without_video_or_segment_gives_missing_not_zero():
    cols, _, _, _ = upstream.derive({"jepa": {**upstream_results()["jepa"], "result": jepa_result(n_videos=0)}})
    assert math.isnan(cols["ai_stenosis_burden"]) and math.isnan(cols["ai_calcif_burden_aki"])
    cols, _, _, _ = upstream.derive({"jepa": {**upstream_results()["jepa"], "result": jepa_result(drop="mid_lad")}})
    assert math.isnan(cols["ai_stenosis_burden"]) and math.isnan(cols["ai_calcif_burden_aki"])


@pytest.mark.parametrize("bad", [
    {"cathef": {**upstream_results()["cathef"], "modelId": "CATH_EF"}},                       # not whitelisted
    {"deeprv": {**upstream_results()["deeprv"], "result": {"predictions": {"abnormalRV": {"probability": 3}}}}},
    {"cathef": {**upstream_results()["cathef"], "result": {"predictions": {}}}},
    {"unknown": {}},
])
def test_unusable_results_are_reported_and_left_missing(bad):
    cols, sources, warnings, _ = upstream.derive(bad)
    assert warnings and not sources
    assert all(math.isnan(v) for v in cols.values())


def test_predict_uses_computed_values_for_blank_ai_fields(client, served):
    data = _predict(client, "JSON", {**form(), "upstreamResults": upstream_results()})
    ai = data["predictions"]["aiInputs"]
    assert ai["values"]["ai_lvef_pct_aki"] == 54.2 and ai["sources"]["deeprv"]["jobId"] == "job-r"
    rows = served[logic.MODEL_NAMES[0]].rows[-1][0]
    inputs = spec.inputs(logic.MODEL_NAMES[0])
    assert rows[inputs.index("ai_lvef_pct_aki")] == 54.2
    for entry in data["predictions"]["outcomes"]:
        assert "ai_lvef_pct" not in entry["missingInputs"]


def test_a_value_typed_on_the_form_overrides_the_computed_one(client, served):
    _predict(client, "JSON", {**form(ai_lvef_pct="35"), "upstreamResults": upstream_results()})
    rows = served[logic.MODEL_NAMES[0]].rows[-1][0]
    assert rows[spec.inputs(logic.MODEL_NAMES[0]).index("ai_lvef_pct_aki")] == 35.0


def test_report_names_the_source_runs_and_render_report_agrees(client, served):
    meta = {**form(), "upstreamResults": upstream_results()}
    stored = _predict(client, "JSON", meta)
    html = base64.b64decode(_predict(client, "HTML", meta)["htmlBase64"]).decode()
    assert "54.2 % · CathEF-CLIP 1.0.4, 2026-12-14" in html
    assert "DeepCORO-JEPA 2.2.6" in html
    assert "No (probability 0.058) · DeepRV-CLIP" in html                  # RV dysfunction at DeepRV's 0.5
    assert "0 severe of 17 segments, sum 0.17" in html
    assert "AI angiography" in html and "Clinical" in html
    rendered = client.post("/inference/render-report", json={"result": stored})
    assert rendered.status_code == 200, rendered.text
    page = rendered.json()["data"]
    page = base64.b64decode(page["htmlBase64"]).decode() if isinstance(page, dict) else page
    assert page == html
    edited = copy.deepcopy(stored)
    edited["predictions"]["aiInputs"]["values"]["ai_lvef_pct_aki"] = 500
    assert client.post("/inference/render-report", json={"result": edited}).status_code != 200


def test_derive_inputs_preview(client):
    r = client.post("/inference/derive-inputs", json={"upstreamResults": upstream_results()})
    assert r.status_code == 200, r.text
    fields = r.json()["data"]["fields"]
    assert fields["ai_lvef_pct"] == {"value": 54.2, "columns": {"ai_lvef_pct_aki": 54.2, "ai_lvef_pct_macehf": 54.2},
                                     "source": "cathef", "sameForAllModels": True,
                                     "display": {"en": "54.2 %", "fr": "54.2 %"}}
    assert fields["ai_rv_abnormal_prob"]["display"]["en"] == "No (probability 0.058)"
    assert fields["ai_calcif_burden"]["sameForAllModels"] is False
    assert client.post("/inference/derive-inputs", json={"other": 1}).status_code == 422


def test_counts_and_yes_no_values_in_the_preview_and_report(client, served):
    res = upstream_results(
        deeprv={**upstream_results()["deeprv"], "result": {"predictions": {"abnormalRV": {"probability": 0.72}}}},
        jepa={**upstream_results()["jepa"], "result": jepa_result(
            prob=0.2, calcif=0.1, cto=("mid_rca",), significant=("mid_lad", "prox_rca", "mid_rca", "om1"),
            severe=("mid_lad", "prox_rca", "mid_rca"), possible=("om1",), calcified=("mid_lad",))})
    fields = client.post("/inference/derive-inputs", json={"upstreamResults": res}).json()["data"]["fields"]
    assert fields["ai_rv_abnormal_prob"]["display"]["en"] == "Yes (probability 0.72)"
    assert fields["ai_stenosis_burden"]["display"]["en"] == "17 segments: 3 severe, 1 flagged by the model (to verify); sum 3.4"
    assert fields["ai_stenosis_burden"]["display"]["fr"] == (
        "17 segments : 3 sévères, 1 lésion signalée par le modèle, à vérifier ; somme 3.4")
    assert fields["ai_calcif_burden"]["display"]["en"] == "1 segment calcified, sum 1.5 (AKI) / 1.3 (MACE/HF)"
    assert fields["ai_occlusion_any"]["display"] == {"en": "Yes", "fr": "Oui"}
    meta = {**form(), "upstreamResults": res}
    stored = _predict(client, "JSON", meta)
    assert stored["predictions"]["aiInputs"]["counts"] == {"calcif_segments_aki": 1, "calcif_segments_macehf": 1,
                                                           "stenosis_possible": 1, "stenosis_severe": 3}
    html = base64.b64decode(_predict(client, "HTML", meta)["htmlBase64"]).decode()
    assert "17 segments: 3 severe, 1 flagged by the model (to verify); sum 3.4" in html and "possible" not in html and "Yes (probability 0.72)" in html
    page = client.post("/inference/render-report", json={"result": stored}).json()["data"]["htmlBase64"]
    assert base64.b64decode(page).decode() == html
    edited = copy.deepcopy(stored)
    edited["predictions"]["aiInputs"]["counts"]["stenosis_severe"] = 30
    assert client.post("/inference/render-report", json={"result": edited}).status_code != 200


def _jepa(result):
    return {"jepa": {**upstream_results()["jepa"], "result": result}}


def test_a_single_side_run_leaves_the_unassessed_values_blank():
    # left-only run: the side check marks the right coronary segments not assessed and forces their calls to False
    result = jepa_result(prob=0.25, calcif=0.2)
    right = {"prox_rca", "mid_rca", "dist_rca", "pda", "posterolateral"}
    for name, seg in result["predictions"]["segments"].items():
        if name in right:
            seg.update(assessed=False, cto=False, thrombus=False, significant=False, calcif=False)
            seg.pop("display_state")
    result["predictions"]["side_check"] = {"not_assessed_side": "right"}
    cols, sources, warnings, counts = upstream.derive(_jepa(result))
    assert math.isnan(cols["ai_stenosis_burden"])
    for ver in upstream.VERSIONS:
        heads = {upstream._segment_name(h) for rule in ("calcif_burden", "occlusion_any", "thrombus_any")
                 for h in upstream.AI_RULES[ver][rule]["heads"]}
        assert heads & right, "every rule reads a right coronary segment"
        for column in ("calcif_burden", "occlusion_any", "thrombus_any"):
            assert math.isnan(cols[f"ai_{column}_{ver}"]), (ver, column)   # never a phantom sum or a false "No"
    assert any("right coronary side was not assessed" in w for w in warnings)
    assert "jepa" in sources and counts == {}


def test_a_jepa_value_that_is_not_true_false_is_not_read_as_no():
    result = jepa_result()
    occlusion_head = upstream._segment_name(upstream.AI_RULES["aki"]["occlusion_any"]["heads"][0])
    result["predictions"]["segments"][occlusion_head]["cto"] = None
    cols, _, warnings, _ = upstream.derive(_jepa(result))
    assert math.isnan(cols["ai_occlusion_any_aki"])
    assert cols["ai_thrombus_any_aki"] == 0.0 and cols["ai_stenosis_burden"] == pytest.approx(0.17)
    assert any("total occlusion (AKI) not used" in w and "cto is not true/false" in w for w in warnings)


def test_an_older_jepa_result_without_lesion_heads_keeps_its_stenosis_burden():
    result = jepa_result()
    for seg in result["predictions"]["segments"].values():
        for key in ("calcif_prob", "cto", "thrombus"):
            del seg[key]
    cols, sources, warnings, _ = upstream.derive(_jepa(result))
    assert cols["ai_stenosis_burden"] == pytest.approx(0.17) and "jepa" in sources
    assert all(math.isnan(cols[f"ai_{c}_{v}"]) for v in upstream.VERSIONS
               for c in ("calcif_burden", "occlusion_any", "thrombus_any"))
    assert any("calcification burden (AKI) not used" in w for w in warnings)
    assert not any("side was not assessed" in w for w in warnings)


def test_a_run_without_video_or_a_missing_segment_is_reported():
    _, _, warnings, _ = upstream.derive(_jepa(jepa_result(n_videos=0)))
    assert warnings == ["DeepCORO-JEPA: the run read no video; its values are not used"]
    _, _, warnings, _ = upstream.derive(_jepa(jepa_result(drop="mid_lad")))
    assert any("stenosis burden not used, segment mid_lad missing" in w for w in warnings)


@pytest.mark.parametrize("code", ["not_found", "not_completed", "not_allowed", "unavailable", "something-else"])
def test_a_run_api_pacs_could_not_use_is_reported(code):
    cols, sources, warnings, _ = upstream.derive({"cathef": {"error": code}, "deeprv": upstream_results()["deeprv"]})
    assert "cathef" not in sources and "ai_lvef_pct_aki" not in cols
    assert len(warnings) == 1 and warnings[0].startswith("CathEF-CLIP: the selected run")
    assert code not in warnings[0] or code in upstream.REFUSALS   # an unknown code is never echoed into the report


def test_a_typed_calcification_burden_must_fit_both_models():
    fields = json.loads((ROOT / "models" / "fields.json").read_text())
    calcif = next(f for f in fields["fields"] if f["id"] == "ai_calcif_burden")
    hi = min(spec.FEATURES[c].si_range[1] for c in calcif["columns"])
    assert calcif["range"] == f"0–{hi:g}"
    info = json.dumps(json.loads((ROOT / "data" / "model_info.json").read_text()), ensure_ascii=False)
    assert f"Calcification burden (0–{hi:g})" in info and "0–15" not in info
    assert logic.COUNT_LIMITS["calcif_segments_macehf"] == len(upstream.AI_RULES["macehf"]["calcif_burden"]["heads"])


def test_the_real_jepa_no_video_answer_is_reported_as_no_video():
    cols, sources, warnings, _ = upstream.derive(_jepa(
        {"diagnosis": "No video could be extracted from the current DICOM series", "predictions": {}}))
    assert warnings == ["DeepCORO-JEPA: the run read no video; its values are not used"]
    assert all(math.isnan(v) for v in cols.values()) and "jepa" in sources


def test_every_flag_is_checked_even_after_a_yes():
    result = jepa_result()
    heads = [upstream._segment_name(h) for h in upstream.AI_RULES["aki"]["occlusion_any"]["heads"]]
    result["predictions"]["segments"][heads[0]]["cto"] = True
    result["predictions"]["segments"][heads[-1]]["cto"] = None
    cols, _, warnings, _ = upstream.derive(_jepa(result))
    assert math.isnan(cols["ai_occlusion_any_aki"])
    assert any("total occlusion (AKI) not used" in w for w in warnings)


@pytest.mark.parametrize("code", [{"code": "not_found"}, ["x"], 3])
def test_an_error_that_is_not_a_known_string_is_a_fixed_warning(code):
    _, sources, warnings, _ = upstream.derive({"cathef": {"jobId": "job-c", "error": code}})
    assert not sources and warnings == ["CathEF-CLIP: " + upstream.REFUSALS["unavailable"]]


@pytest.mark.parametrize("code", [None, ""])
def test_an_empty_error_does_not_refuse_a_result(code):
    cols, sources, warnings, _ = upstream.derive({"cathef": {**upstream_results()["cathef"], "error": code}})
    assert warnings == [] and "cathef" in sources and cols["ai_lvef_pct_aki"] == 54.2


def test_a_segment_only_one_version_reads_names_that_version(client):
    aki_only = sorted({upstream._segment_name(h) for h in upstream.AI_RULES["aki"]["calcif_burden"]["heads"]}
                      - {upstream._segment_name(h) for h in upstream.AI_RULES["macehf"]["calcif_burden"]["heads"]})
    assert aki_only, "the AKI rules read a segment the MACE/HF rules do not"
    result = jepa_result()
    del result["predictions"]["segments"][aki_only[0]]["calcif_prob"]
    cols, _, warnings, _ = upstream.derive(_jepa(result))
    assert math.isnan(cols["ai_calcif_burden_aki"]) and cols["ai_calcif_burden_macehf"] == pytest.approx(13 * 0.002)
    assert any("calcification burden (AKI) not used" in w for w in warnings)
    assert not any("MACE/HF" in w for w in warnings)
    # the preview shows the value the MACE/HF model uses rather than blank
    r = client.post("/inference/derive-inputs", json={"upstreamResults": _jepa(result)})
    field = r.json()["data"]["fields"]["ai_calcif_burden"]
    assert field["value"] == pytest.approx(13 * 0.002) and field["columns"]["ai_calcif_burden_aki"] is None


# -- 1.2.3: the segments JEPA flags but shows below its severe limit are no longer called "possible" ------------------

FIXTURES = Path(__file__).parent / "fixtures"


def _stored_with(client, possible):
    res = upstream_results(jepa={**upstream_results()["jepa"], "result": jepa_result(prob=0.2, severe=("mid_lad",), possible=possible)})
    return _predict(client, "JSON", {**form(), "upstreamResults": res})


def _page(client, stored):
    answer = client.post("/inference/render-report", json={"result": stored})
    assert answer.status_code == 200, answer.text
    return base64.b64decode(answer.json()["data"]["htmlBase64"]).decode()


def test_flagged_segments_in_the_report_in_both_languages(client, served, monkeypatch):
    stored = _stored_with(client, ("om1", "prox_rca"))
    assert stored["predictions"]["aiInputs"]["wording"] == "flagged"
    assert stored["predictions"]["aiInputs"]["counts"]["stenosis_possible"] == 2   # the stored count keeps its name
    monkeypatch.setattr(logic, "REPORT_FR", True)
    page = _page(client, stored)
    assert "17 segments: 1 severe, 2 flagged by the model (to verify); sum 3.4 · DeepCORO-JEPA" in page
    assert "17 segments : 1 sévère, 2 lésions signalées par le modèle, à vérifier ; somme 3.4 · DeepCORO-JEPA" in page
    assert "possible" not in page


def test_without_a_flagged_segment_the_result_is_that_of_1_2_2(client, served):
    stored = _stored_with(client, ())
    assert "wording" not in stored["predictions"]["aiInputs"] and "1 severe of 17 segments, sum 3.4" in _page(client, stored)


@pytest.mark.parametrize("name, french", [("en", False), ("en_fr", True)])
def test_a_result_stored_by_1_2_2_is_drawn_byte_for_byte(client, monkeypatch, name, french):
    """Result and pages written by the code of 1.2.2."""
    monkeypatch.setattr(logic, "REPORT_FR", french)
    stored = json.loads((FIXTURES / "stored_1.2.2_response.json").read_text(encoding="utf-8"))
    expected = (FIXTURES / f"stored_1.2.2_report_{name}.html").read_text(encoding="utf-8")
    assert "1 severe, 2 possible of 17 segments" in expected
    assert _page(client, stored) + "\n" == expected


@pytest.mark.parametrize("possible, value", [(("om1",), "possible"), (("om1",), None), (("om1",), "<b>x</b>"), ((), "flagged")])
def test_a_wording_this_model_did_not_write_is_refused(client, served, possible, value):
    stored = _stored_with(client, possible)
    stored["predictions"]["aiInputs"]["wording"] = value
    assert client.post("/inference/render-report", json={"result": stored}).status_code == 422
