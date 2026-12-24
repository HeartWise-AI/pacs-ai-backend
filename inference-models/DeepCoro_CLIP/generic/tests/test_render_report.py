"""The report of DeepCoro_CLIP generic and /inference/render-report, without the model. All results are synthetic."""
from __future__ import annotations

import base64
import copy
import json
import os
import re
import sys
from html import unescape
from pathlib import Path

import pytest
import torch
from fastapi.testclient import TestClient

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import report_html  # noqa: E402
from logic import CustomPredictionService  # noqa: E402
from report_input import (FINDINGS, NO_DIAGNOSTIC_RUN_RESULT, NO_VIDEO_RESULT, UNREAD_RESULT, ResultError,  # noqa: E402
                          segment_names)  # noqa: E402

CLASS_MAPPING = json.loads((ROOT / "models" / "class_mapping.json").read_text(encoding="utf-8"))
NAMES = segment_names(CLASS_MAPPING)
ENGLISH = re.compile(r"\b(the|with|not|threshold|flagged|estimate|occluded|Severe|Mild|possible significant|runs?|shown|Left main)\b")
FRENCH = re.compile(r"\b(seuil|signalé|estimation|sévère|coronaire droite|IVA|tronc commun|injections?|Lecture)\b", re.I)


@pytest.fixture(scope="module")
def client():
    cwd = os.getcwd()
    os.chdir(ROOT)  # main.py reads config.json, data/ and docs/ from the working directory
    try:
        import main
    finally:
        os.chdir(cwd)
    return TestClient(main.app)  # no `with`: the startup idle watcher is not started


def raw_outputs(**changes) -> dict:
    """Raw outputs of the heads, nothing flagged; raw_outputs(mid_lad_stenosis=48.0, mid_lad_stenosis_binary=2.0): the %
    as is, a probability as a multiple of its threshold."""
    out = {}
    for key, head in CLASS_MAPPING.items():
        value = changes.pop(key, None)
        out[key] = torch.tensor((0.6 if value is None else value) if "threshold" not in head else
                                min(head["threshold"] * (0.4 if value is None else value), 0.99), dtype=torch.float64)
    assert not changes, changes
    return out


def stored(**changes) -> dict:
    """The JSON-mode answer for these outputs, written by the code that serves predict, as the caller stores it."""
    service = CustomPredictionService()
    CustomPredictionService.read_class_mapping()
    predictions = service._process_predictions(raw_outputs(**changes))
    return json.loads(json.dumps({"diagnosis": service._get_diagnosis(predictions), "predictions": predictions,
                                  "modelRecommendations": service._model_recommendations(predictions)}))


DISEASED = dict(prox_lad_stenosis=86.4, prox_lad_stenosis_binary=4.0, mid_lad_stenosis=48.0, mid_lad_stenosis_binary=2.0,
                left_main_stenosis_binary=1.5, prox_lcx_stenosis=2.1, prox_lcx_stenosis_binary=1.2, prox_rca_stenosis=24.0,
                prox_lad_calcif_binary=2.0, prox_lcx_thrombus=3.0, mid_rca_cto=3.0, lvp_stenosis_binary=1.5)


def visible(html: str) -> str:
    """What a reader can see or hover, without the style sheet."""
    html = re.sub(r"<style>.*?</style>", "", html, flags=re.S)
    attributes = " ".join(re.findall(r'(?:title|alt|aria-label)="([^"]*)"', html))
    return unescape(re.sub(r"<[^>]+>", " ", html) + " " + attributes)


def post(client, result, query=""):
    return client.post(f"/inference/render-report{query}", json={"result": result})


def html_of(response) -> str:
    assert response.status_code == 200, response.text
    return base64.b64decode(response.json()["data"]["htmlBase64"]).decode("utf-8")


def reading(html: str) -> list[str]:
    box = html[html.index('id="final-reading"'):html.index("</section>", html.index('id="final-reading"'))]
    return [unescape(x) for x in re.findall(r"<dd>(.*?)</dd>", box)]


def table_row(html: str, name: str) -> str:
    return re.search(rf"<tr title[^>]*><td>{re.escape(name)}(?:<|</td>).*?</tr>", html).group()


def test_final_reading_in_both_languages():
    result = stored(**DISEASED)
    assert reading(CustomPredictionService.report_html(result, "en")) == [
        "left main possible significant lesion.",
        "prox LAD severe ~90%, then mid LAD moderate to severe ~50%; calcification flag: prox LAD.",
        "prox LCx possible significant lesion; thrombus flag: prox LCx.",
        "no stenosis flagged, mild disease by the estimated %; CTO flag: mid RCA.",
        "not provided (schema drawn right dominant)."]
    assert reading(CustomPredictionService.report_html(result, "fr"))[1] == (
        "IVA proximale sévère ~90 %, puis IVA moyenne modérée à sévère ~50 % ; calcification signalée : IVA proximale.")


def test_each_language_is_complete_and_nothing_is_an_escaped_tag():
    result = stored(**DISEASED)
    french, english = (CustomPredictionService.report_html(result, lang) for lang in ("fr", "en"))
    assert ENGLISH.findall(visible(french)) == [] and FRENCH.findall(visible(english)) == []
    assert '<html lang="fr">' in french and '<html lang="en">' in english
    for html in (french, english, CustomPredictionService.report_html(result)):
        assert not re.search(r"</?(strong|br|b)\b", visible(html)) and "&lt;br" not in html and "None" not in visible(html)


def test_without_a_language_headings_and_reading_are_in_both():
    html = CustomPredictionService.report_html(stored(**DISEASED))
    assert "Final reading · Lecture finale" in html and len(reading(html)) == 10
    assert "Severe · Sévère" in html and "Possible lesion · Lésion possible" in html


def test_a_percentage_is_shown_only_where_the_estimate_is_usable():
    html = CustomPredictionService.report_html(stored(**DISEASED, om1_stenosis=1.0, om1_stenosis_binary=2.0), "en")
    assert "~90%" in table_row(html, "Proximal LAD") and "Severe" in table_row(html, "Proximal LAD")
    assert "~20%" in table_row(html, "Proximal RCA") and "Mild" in table_row(html, "Proximal RCA")
    for name in ("Left main", "First obtuse marginal", "Proximal LCx"):  # flagged with an estimate near 0%
        row = table_row(html, name)
        assert '<td class="num">–</td>' in row and "Possible lesion" in row
    for name in ("Mid RCA", "Distal RCA"):
        row = table_row(html, name)
        assert '<td class="num">–</td>' in row and "Stenosis not flagged" in row


@pytest.mark.parametrize("estimate, factor, shown, state", [
    (70.0, 2.0, 70, "severe"), (69.9, 2.0, 69, "possible"), (5.0, 2.0, 5, "possible"), (4.9, 2.0, None, "possible"),
    (4.9, 0.4, None, "not_flagged"), (38.0, 0.4, 38, "not_flagged"), (88.0, 0.4, 69, "not_flagged")])
def test_shown_percentage_and_state(estimate, factor, shown, state):
    result = stored(mid_lad_stenosis=estimate, mid_lad_stenosis_binary=factor)
    v = report_html.segments_of(result["predictions"], CLASS_MAPPING)["mid_lad"]
    assert (v["display_pct"], v["display_state"]) == (shown, state) and v["stenosis_pct"] == estimate


def notes(html: str) -> list[str]:
    box = html[html.index('id="final-reading"'):html.index("</section>", html.index('id="final-reading"'))]
    return [unescape(x) for x in re.findall(r'<p class="note-line">(.*?)</p>', box)]


def body(html: str) -> str:
    return html[html.index("</style>"):]


def test_lesion_calls_are_named_in_the_reading_and_the_table_and_not_drawn():
    html = CustomPredictionService.report_html(stored(**DISEASED), "en")
    assert "Calcified" in table_row(html, "Proximal LAD") and "Thrombus" in table_row(html, "Proximal LCx")
    assert "CTO flag" in table_row(html, "Mid RCA")
    svg = html[html.index("<svg class=\"schema\""):html.index("</svg>")]
    assert "cto-mark" not in svg and 'class="thrombus"' not in svg and 'class="calc"' not in svg
    assert "thrombus flag: prox LCx" in reading(html)[2] and "CTO flag: mid RCA" in reading(html)[3]


@pytest.mark.parametrize("call, en, fr_text", [("thrombus", "Thrombus flag", "Thrombus signalé"), ("cto", "CTO flag", "CTO signalée")])
def test_a_lesion_call_without_a_stenosis_flag_is_never_reassuring(call, en, fr_text):
    result = stored(**{f"mid_rca_{call}": 3.0, "mid_rca_stenosis": 0.6})
    english, french = (CustomPredictionService.report_html(result, lang) for lang in ("en", "fr"))
    assert reading(english)[3] == f"no stenosis flagged; {en[0].lower() if call == 'thrombus' else en[0]}{en[1:]}: mid RCA."
    assert reading(french)[3] == f"aucune sténose signalée ; {'t' if call == 'thrombus' else 'C'}{fr_text[1:]} : CD moyenne."
    assert notes(english)[0] == f"{en}: mid RCA. These flags raise many false alarms: check them on the angiogram."
    assert notes(french)[0] == (f"{fr_text} : CD moyenne. Ces signalements donnent beaucoup de fausses alertes : à vérifier "
                                "sur l'angiographie.")
    assert "Stenosis not flagged" in table_row(english, "Mid RCA") and "cat-chip grey" in table_row(english, "Mid RCA")


def test_a_segment_that_is_not_flagged_is_neutral_because_it_may_not_have_been_imaged():
    """The result has the same shape whichever side was imaged, so nothing is green or normal, and the page says why."""
    result = stored(**{f"{g}_stenosis": 0.0 for g in NAMES})
    for lang in (None, "en", "fr"):
        html = CustomPredictionService.report_html(result, lang)
        assert not re.search(r"(cat-chip|dot|band-)[ -]?green", body(html))
        table = html[html.index('<div class="tables">'):html.index("</section>", html.index('<div class="tables">'))]
        svg = html[html.index('<svg class="schema"'):html.index("</svg>")]
        for part in (" ".join(reading(html)), table, svg):
            assert not re.search(r"\bnormal|no significant disease|pas de maladie|>0\s?%", part, re.I)
        assert report_html.SIDES[lang == "fr"] in notes(html)
    assert notes(CustomPredictionService.report_html(result, "en")) == [report_html.SIDES[0]]


def test_calls_on_the_posterior_lv_branch_are_visible():
    result = stored(lvp_stenosis_binary=2.0, lvp_thrombus=1.5, lvp_cto=1.5)
    assert notes(CustomPredictionService.report_html(result, "en"))[:2] == [
        "Thrombus flag: posterior LV branch. CTO flag: posterior LV branch. These flags raise many false alarms: check them "
        "on the angiogram.",
        "Flagged on the posterior LV branch, which is not on the schema: stenosis, thrombus, CTO."]
    assert notes(CustomPredictionService.report_html(result, "fr"))[1] == (
        "Signalé sur la branche ventriculaire gauche postérieure, absente du schéma : sténose, thrombus, CTO.")


@pytest.mark.parametrize("estimate, factor, text, words", [
    (88.0, 0.4, "~65%", "intermediate ~65%"), (67.0, 2.0, "~65%", "moderate to severe ~65%"),
    (64.0, 2.0, "~60%", "moderate to severe ~60%"), (70.0, 2.0, "~70%", "severe ~70%")])
def test_only_a_severe_segment_reads_70(estimate, factor, text, words):
    html = CustomPredictionService.report_html(stored(mid_lad_stenosis=estimate, mid_lad_stenosis_binary=factor), "en")
    assert f'<td class="num">{text}</td>' in table_row(html, "Mid LAD") and f"mid LAD {words}." in reading(html)
    assert f"Mid LAD {text}<" in html


@pytest.mark.parametrize("factor", [0.4, 2.0])
def test_an_estimate_that_is_not_shown_is_in_the_hover_text_and_the_method(factor):
    html = CustomPredictionService.report_html(stored(D1_stenosis=85.0, D1_stenosis_binary=factor), "en")
    assert '<td class="num">–</td>' in table_row(html, "First diagonal")
    assert "no % shown (model estimate 85.0%)" in table_row(html, "First diagonal")
    assert re.search(r"First diagonal: no % shown \(model estimate 85\.0%\)", html[:html.index("</svg>")])
    assert "est. 85%" in html[html.index('id="method"'):]
    assert "usually stays near 0%" in re.sub(r"\s+", " ", html)


def test_the_text_about_the_thresholds_is_true_of_the_class_mapping():
    cuts = [v["threshold"] for k, v in CLASS_MAPPING.items() if k.endswith(("_calcif_binary", "_thrombus", "_cto"))]
    assert len(cuts) == 54 and sum(c < 0.03 for c in cuts) > 27 and max(cuts) == 0.5 and cuts.count(0.5) == 13
    html = CustomPredictionService.report_html(stored(), "en")
    assert "often below 0.03 and 0.5 for some" in html and "low thresholds" not in html and "orange" not in body(html)
    assert "yellow, dashed outline" in html


def test_the_report_says_what_the_model_does_not_give():
    result = stored()
    assert "Not provided by this model: coronary dominance" in CustomPredictionService.report_html(result, "en")
    assert "Non fourni par ce modèle : dominance coronaire" in CustomPredictionService.report_html(result, "fr")
    assert reading(CustomPredictionService.report_html(result, "en"))[:4] == ["no stenosis flagged."] * 4


def test_the_stored_urgent_recommendation_is_not_printed():
    result = stored(prox_lcx_thrombus=3.0)
    assert "URGENT EVALUATION" in result["modelRecommendations"]["en"]
    assert "URGENT" not in CustomPredictionService.report_html(result) and "URGENT" not in CustomPredictionService.report_html(result, "fr")


RELEASED = json.loads((ROOT / "tests" / "fixtures" / "stored_1.1.2_results.json").read_text(encoding="utf-8"))["results"]


@pytest.mark.parametrize("name, line", [
    ("diseased", (1, "prox LAD severe ~90%, then mid LAD moderate to severe ~50%; calcification flag: prox LAD.")),
    ("lesion_flags_without_stenosis", (3, "no stenosis flagged; thrombus flag: mid RCA; CTO flag: mid RCA.")),
    ("nothing_flagged", (1, "no stenosis flagged."))])
def test_results_written_by_the_released_1_1_2_are_accepted(client, name, line):
    """The fixture is what the code of the 1.1.2 image answered for synthetic outputs of the heads."""
    html = html_of(post(client, RELEASED[name], "?language=en"))
    assert reading(html)[line[0]] == line[1]
    assert html_of(post(client, RELEASED[name], "?language=fr")) != html


def test_the_1_1_2_answer_without_a_diagnostic_run_is_accepted(client):
    assert "No diagnostic left or right" in html_of(post(client, RELEASED["no_diagnostic_run"]))


def test_a_stored_result_renders_the_html_mode_report(client, monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    monkeypatch.setattr(CustomPredictionService, "_select_diagnostic_runs", lambda self, dicoms: ["run"])
    monkeypatch.setattr(CustomPredictionService, "_run_inference", lambda self, dicoms: raw_outputs(**DISEASED))
    body = {"seriesInstanceImages": {}, "seriesInstanceMetadata": {}}
    answers = {mode: client.post("/inference/predict", json={**body, "outputMode": mode}).json()["data"] for mode in ("JSON", "HTML")}
    monkeypatch.setattr(CustomPredictionService, "_run_inference", lambda *a: pytest.fail("the model ran"))
    response = post(client, answers["JSON"])
    assert html_of(response) == base64.b64decode(answers["HTML"]["htmlBase64"]).decode("utf-8")
    import main
    assert response.json()["data"]["modelVersion"] == main.served_model_info["version"] == "1.2.1"


def test_a_result_reordered_by_the_database_is_accepted(client):
    """jsonb sorts the keys, keeps whole numbers without a decimal point and drops the sign of -0.0."""
    result = stored(**DISEASED, mid_rca_stenosis=-0.0, mid_rca_stenosis_binary=2.0)
    assert "blocked (-0.0%)" in result["diagnosis"]
    expected = html_of(post(client, result))
    result["predictions"] = {k: dict(sorted(v.items())) for k, v in sorted(result["predictions"].items())}
    result["predictions"]["Mid RCA"]["regression"] = 0
    assert html_of(post(client, result)) == expected
    assert html_of(post(client, {"success": True, "message": "", "data": result})) == expected


@pytest.mark.parametrize("query, lang", [("?language=fr", "fr"), ("?language=fr-CA", "fr"), ("?language=EN", "en"),
                                         ("", None), ("?language=es", None), ("?language=%3Cscript%3E", None)])
def test_language_of_the_endpoint(client, query, lang):
    result = stored(**DISEASED)
    assert html_of(post(client, result, query)) == CustomPredictionService.report_html(result, lang)


def test_the_answer_without_a_diagnostic_run(client):
    assert "Aucune séquence diagnostique" in html_of(post(client, NO_DIAGNOSTIC_RUN_RESULT, "?language=fr"))
    assert "No diagnostic left or right" in html_of(post(client, NO_DIAGNOSTIC_RUN_RESULT))
    changed = {**NO_DIAGNOSTIC_RUN_RESULT, "diagnosis": "<script>alert(1)</script>"}
    assert post(client, changed).status_code == 422


@pytest.fixture
def without_model(monkeypatch):
    """predict with the real decoding, no weights and one run kept by the filter that is not a readable video."""
    import pydicom
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    monkeypatch.setattr(CustomPredictionService, "model_config", {"VideoMILWrapper": {"num_videos": 10}, "VideoEncoder": {"num_frames": 16}}, raising=False)
    monkeypatch.setattr(CustomPredictionService, "models", {"video_mil_wrapper": None}, raising=False)
    monkeypatch.setattr(CustomPredictionService, "_select_diagnostic_runs", lambda self, dicoms: [pydicom.Dataset()])


def predicted(client, mode="JSON"):
    return client.post("/inference/predict", json={"seriesInstanceImages": {}, "seriesInstanceMetadata": {}, "outputMode": mode})


def assert_unread_page(html: str, lang: str | None, old: bool):
    seen = visible(html)
    for i, code in enumerate(("en", "fr")):
        for text, shown in ((report_html.UNREAD[i], True), (report_html.UNREAD_NOTE[i], True), (report_html.UNREAD_OLD[i], old)):
            assert (text in seen) == (shown and lang in (None, code))
    body_html = body(html)
    assert "<svg" not in body_html and "<table" not in body_html and "final-reading" not in body_html
    assert not re.search(r"\bnormal|no stenosis|aucune sténose|not flagged|non signalé|no significant|LAD|IVA|Error in|Erreur dans", seen, re.I)


@pytest.mark.parametrize("query, lang", [("", None), ("?language=en", "en"), ("?language=fr", "fr")])
def test_a_study_without_a_readable_video_from_predict_to_the_report(client, without_model, query, lang):
    """The chain: predict finds no video it can decode, its answer is stored, the report of the stored answer says so."""
    answer = predicted(client)
    assert answer.status_code == 200 and answer.json()["success"] and answer.json()["data"] == NO_VIDEO_RESULT
    html = html_of(post(client, json.loads(json.dumps(answer.json()["data"])), query))
    assert_unread_page(html, lang, old=False)
    if lang is None:
        assert base64.b64decode(predicted(client, "HTML").json()["data"]["htmlBase64"]).decode("utf-8") == html


def test_a_video_without_a_frame_is_not_readable(client, without_model, monkeypatch):
    import numpy as np
    monkeypatch.setattr(CustomPredictionService, "process_dicom_to_video", lambda self, dicom, name: np.asarray([]))
    assert predicted(client).json()["data"] == NO_VIDEO_RESULT


@pytest.mark.parametrize("mode", ["JSON", "HTML"])
def test_a_failed_forward_pass_is_an_error_and_not_a_result(client, without_model, monkeypatch, mode):
    import numpy as np
    monkeypatch.setattr(CustomPredictionService, "process_dicom_to_video",
                        lambda self, dicom, name: np.zeros((20, 32, 32, 3), dtype=np.uint8))
    answer = predicted(client, mode)  # the wrapper is None: the pass raises
    assert answer.status_code == 500 and answer.json()["success"] is False
    assert "Inference failed" in answer.json()["message"]


@pytest.mark.parametrize("query, lang", [("", None), ("?language=en", "en"), ("?language=fr", "fr")])
def test_the_error_text_stored_by_1_1_2_gets_the_same_page(client, query, lang):
    assert RELEASED["no_readable_video"] == UNREAD_RESULT  # written by the 1.1.2 code
    assert_unread_page(html_of(post(client, RELEASED["no_readable_video"], query)), lang, old=True)


@pytest.mark.parametrize("result", [NO_VIDEO_RESULT, UNREAD_RESULT])
def test_an_answer_without_a_reading_is_accepted_only_word_for_word(client, result):
    for key in ("diagnosis", "predictions"):
        assert post(client, {**result, key: "<script>alert(1)</script>"}).status_code == 422
    assert post(client, {**result, "extra": 1}).status_code == 422


def _set(*path_and_value):
    *path, value = path_and_value

    def change(result):
        for key in path[:-1]:
            result = result[key]
        result[path[-1]] = value
    return change


@pytest.mark.parametrize("change, where", [
    (_set("diagnosis", "Model diagnosis: <script>"), "diagnosis"),
    (_set("modelRecommendations", "en", "<strong>x</strong>"), "modelRecommendations"),
    (_set("predictions", "Mid LAD", "regression", 100.1), "predictions.Mid LAD.regression"),
    (_set("predictions", "Mid LAD", "regression", "48"), "predictions.Mid LAD.regression"),
    (_set("predictions", "Mid LAD", "stenosis_prob", True), "predictions.Mid LAD.stenosis_prob"),
    (_set("predictions", "Mid LAD", "stenosis_prob", 0.0001), "predictions.Mid LAD.diagnosis_stenosis"),
    (_set("predictions", "Mid LAD", "diagnosis_cto", "cto"), "predictions.Mid LAD.diagnosis_cto"),
    (_set("predictions", "Mid LAD", "extra", 1), "predictions.Mid LAD"),
    (_set("predictions", "New vessel", {}), "predictions"),
    (_set("predictions", []), "predictions"),
    (_set("extra", 1), "result"),
])
def test_a_result_this_model_did_not_write_is_refused(client, change, where):
    result = copy.deepcopy(stored(**DISEASED))
    change(result)
    response = post(client, result)
    assert response.status_code == 422 and f"{where}: " in response.json()["message"] and "script" not in response.text


def test_malformed_and_oversize_bodies(client):
    url = "/inference/render-report"
    assert client.post(url, content=b"{").status_code == 422
    assert client.post(url, content=b'{"result": NaN}').status_code == 422
    assert client.post(url, json={"result": stored(), "language": "fr"}).status_code == 422
    assert client.post(url, content=b" " * (64 * 1024 + 1)).status_code == 413


def test_model_info_and_openapi_document_the_report():
    info = json.loads((ROOT / "data" / "model_info.json").read_text(encoding="utf-8"))
    assert info["capabilities"] == {"renderReport": True}
    openapi = json.loads((ROOT / "docs" / "openapi.json").read_text(encoding="utf-8"))
    operation = openapi["paths"]["/inference/render-report"]["post"]
    assert [p["name"] for p in operation["parameters"]] == ["language"] and set(operation["responses"]) == {"200", "413", "422"}
    CustomPredictionService.report_html(operation["requestBody"]["content"]["application/json"]["example"]["result"], "fr")


@pytest.mark.parametrize("dockerfile", ["Dockerfile", "Dockerfile.local"])
def test_the_image_copies_every_python_module(dockerfile):
    copied = set(re.findall(r"^COPY (\S+\.py) \.$", (ROOT / dockerfile).read_text(encoding="utf-8"), re.M))
    needed = {p.name for p in ROOT.glob("*.py")} - {"download_run_filter.py", "download_model.py"}
    assert needed <= copied


def test_every_segment_and_finding_of_the_class_mapping_is_known():
    from coronary_report import SEGMENT_NAMES, SEGMENT_NAMES_FR
    assert set(NAMES) == set(SEGMENT_NAMES) == set(SEGMENT_NAMES_FR)
    assert {f"{g}_{suffix}" for g in NAMES for suffix, *_ in FINDINGS.values()} == {k for k, v in CLASS_MAPPING.items() if "threshold" in v}
    with pytest.raises(ResultError):
        CustomPredictionService.report_html(None)


# DeepCORO-JEPA 2.2.10 and 2.2.11 changed its words (rules fr7) in the shared final_reading.py. This report stays on fr3.
@pytest.mark.parametrize("estimate, factor, number, words, french", [
    (28.0, 2.0, "~30%", "mild to moderate ~30%", "légère à modérée ~30 %"),
    (30.0, 0.4, "~30%", "moderate ~30%", "modérée ~30 %"), (47.0, 0.4, "~50%", "moderate ~50%", "modérée ~50 %"),
    (42.0, 2.0, "~40%", "moderate to severe ~40%", "modérée à sévère ~40 %"),
    (50.0, 0.4, "~50%", "intermediate ~50%", "intermédiaire ~50 %"), (68.0, 0.4, "~65%", "intermediate ~65%", "intermédiaire ~65 %"),
    (88.0, 2.0, "~90%", "severe ~90%", "sévère ~90 %"), (92.0, 2.0, "~90%", "critical ~90%", "critique ~90 %"),
    (99.0, 2.0, "~90%", "critical ~90%", "critique ~90 %")])
def test_the_scale_of_deepcoro_jepa_2_2_10_does_not_reach_this_report(estimate, factor, number, words, french):
    result = stored(mid_lad_stenosis=estimate, mid_lad_stenosis_binary=factor)
    html, page = (CustomPredictionService.report_html(result, lang) for lang in ("en", "fr"))
    assert f"mid LAD {words}." in reading(html) and f"IVA moyenne {french}." in reading(page)
    assert f'<td class="num">{number}</td>' in table_row(html, "Mid LAD")
    assert ">Flagged<" not in html and "flagged by the model" not in html and "display_severity" not in json.dumps(result)
    assert "1–69%</span>" in html and "</i>Severe: flagged and ≥70%</span>" in html and "(fr3)" in html


@pytest.mark.parametrize("factor, words, chip", [(0.4, "no stenosis flagged", "grey"), (2.0, "left main possible significant lesion", "yellow possible")])
def test_the_left_main_of_this_report_does_not_follow_the_45_of_deepcoro_jepa(factor, words, chip):
    """DeepCORO-JEPA 2.2.11 counts a left main from 45% as severe, in its own final reading (fr7). This report shows no % for the
    left main; its call and the 50% of the shared drawing are those of before."""
    from coronary_report import severe_from
    assert severe_from("left_main") == 50
    html = CustomPredictionService.report_html(stored(left_main_stenosis=47.0, left_main_stenosis_binary=factor), "en")
    assert f"{words}." in reading(html) and f'cat-chip {chip}"' in table_row(html, "Left main")
    assert "left main ≥45%" not in html and "left main 45%" not in html and "(fr3)" in html
