"""The conclusion names only the sources that contributed to it (0.1.11), and /inference/render-report draws the
results stored by earlier versions as before. Invented values only (no PHI)."""
import asyncio
import base64
import copy
import hashlib
import json
import re
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
STORED = json.loads((ROOT / "tests/fixtures/stored_reports_0.1.10.json").read_text(encoding="utf-8"))
AI_ONLY = {"en": "No significant abnormality detected (AI only)", "fr": "Aucune anomalie significative détectée (IA seule)"}
BOTH = {"en": "No significant abnormality detected (measured + AI)",
        "fr": "Aucune anomalie significative détectée (mesures + IA)"}


def _case(name):
    return copy.deepcopy(next(case for case in STORED if case["name"] == name)["payload"])


def _drawn(payload):
    import main
    return main._render_stored_result(payload)


@pytest.mark.parametrize("case", STORED, ids=[c["name"] for c in STORED])
def test_a_result_stored_by_an_earlier_version_is_drawn_byte_for_byte_as_before(case):
    assert _drawn(copy.deepcopy(case["payload"])) == case["html"]


def _predict(monkeypatch, predictions, measured=None, sex=None):
    """The JSON and HTML answers of one prediction, without the network."""
    from logic import CustomPredictionService
    service = CustomPredictionService.__new__(CustomPredictionService)
    monkeypatch.setattr(service, "_guarded_inference", lambda request: copy.deepcopy(predictions), raising=False)
    monkeypatch.setattr(service, "_request_measured", lambda: measured, raising=False)
    service._request_sex = sex
    data = asyncio.run(service._handle_json_output(None))
    page = asyncio.run(service._handle_html_output(None))["htmlBase64"]
    return json.loads(json.dumps(data)), base64.b64decode(page).decode("utf-8")


@pytest.mark.parametrize("name,text", [
    ("normal, no measurement", AI_ONLY),
    ("normal, SR without a value", AI_ONLY),
    ("normal, a measured value without a cut-off", AI_ONLY),
    ("normal, measured values that have a cut-off", BOTH),
])
def test_a_new_result_says_the_same_in_json_html_and_the_redrawn_report(monkeypatch, name, text):
    from utils import echo_report
    payload = _case(name)
    data, page = _predict(monkeypatch, payload["result"]["predictions"], payload.get("measured"), payload.get("sex"))
    report = data["structuredReport"]
    assert report["noAbnormalityText"] == text
    for lang in ("en", "fr"):
        assert echo_report.conclusion_lines(report, lang) == [text[lang]]
        assert f"<li>{text[lang]}</li>" in page
    assert _drawn({**payload, "result": data}) == page


def test_an_ai_finding_without_a_measurement_mentions_none(monkeypatch):
    data, page = _predict(monkeypatch, _case("AI finding, no measurement")["result"]["predictions"])
    assert [i["line"]["fr"] for i in data["structuredReport"]["conclusion"]] == [
        "Ventricule droit — Dysfonction systolique VD (estimation IA, 90 %, seuil 10 %)"]
    conclusion = page[page.index('id="conclusion"'):]
    assert "mesur" not in conclusion.lower() and "measure" not in conclusion.lower()


def _sr(summary, grading=None):
    return {"schema": "echo-sr-measurements/1", "measurements": [], "summary": summary, "asGrading": grading}


SEVERE_AS = _sr({"avVmax": {"value": 4.5, "unit": "m/s"}}, {"grade": "severe", "label": "Severe AS (measured)",
                                                           "labelFr": "Sténose aortique sévère (mesurée)", "basis": []})
LOW_EF = _sr({"lvef": {"value": 32.0, "unit": "%"}})
AVA_ONLY = {**_sr({"ava": {"value": 0.7, "unit": "cm2"}}), "measurements": [
    {"site": "Aortic Valve", "measurement": "Cardiovascular Orifice Area", "value": 0.7, "unit": "cm2"}]}


@pytest.mark.parametrize("sex", [None, "male", "female"])
@pytest.mark.parametrize("measured,line", [
    (None, None), (SEVERE_AS, "Valve aortique — Sténose aortique sévère (mesuré: Vmax 4,50 m/s)"),
    (LOW_EF, "(mesuré: FEVG 32 %)"), (AVA_ONLY, None)], ids=["no SR", "severe AS", "low LVEF", "AVA alone"])
@pytest.mark.parametrize("predicted", ["normal", "AI finding", "not run"])
def test_a_new_result_is_redrawn_as_the_page_of_its_prediction(monkeypatch, predicted, measured, line, sex):
    """api-pacs sends the stored result only: the SR values and the sex are in its structuredReport."""
    data, page = _predict(monkeypatch, _case(f"{predicted}, no measurement")["result"]["predictions"], measured, sex)
    assert _drawn({"result": data}) == page
    if line:
        assert line in page and "Aucune anomalie" not in page


def test_measured_values_sent_with_the_result_are_drawn_with_the_stored_sex(monkeypatch):
    data, _ = _predict(monkeypatch, _case("normal, no measurement")["result"]["predictions"], None, "female")
    page = _drawn({"result": data, "measured": SEVERE_AS})
    assert "Sténose aortique sévère (mesuré: Vmax 4,50 m/s)" in page and "Patient sex unknown" not in page


def _without(key):
    return lambda report: report.pop(key)


@pytest.mark.parametrize("damage", [
    _without("sections"), _without("conclusion"), _without("noAbnormalityText"),
    lambda r: r.update(conclusionSources=None), lambda r: r.update(schema="other"),
    lambda r: r.update(noAbnormalityText={"en": "x"}), lambda r: r.update(conclusion=[{"line": {"en": "x"}}]),
])
def test_a_damaged_stored_report_is_refused(monkeypatch, damage):
    import main
    data, _ = _predict(monkeypatch, _case("normal, no measurement")["result"]["predictions"])
    damage(data["structuredReport"])
    with pytest.raises(main.ResultError):
        _drawn({"result": data})


def test_an_earlier_result_whose_report_had_failed_is_drawn_as_before():
    case = next(c for c in STORED if c["name"] == "normal, stored before the structured report")
    payload = copy.deepcopy(case["payload"])
    payload["result"]["structuredReport"] = None
    assert _drawn(payload) == case["html"]


NOT_ASSESSED = {"en": "Not assessed: this report could not interpret any result",
                "fr": "Non évalué : ce rapport n'a pu interpréter aucun résultat"}


def _finding():
    predictions = _case("AI finding, no measurement")["result"]["predictions"]
    predictions["allHeads"]["aortic_regurgitation_grade"] = {
        "type": "ordinal", "grade": "severe", "probabilities": {"normal": 0.1, "moderate": 0.2, "severe": 0.7}}
    return predictions


def _raise(*args, **kwargs):
    raise ValueError("broken")


FLAGGED = [("RV systolic dysfunction", "Dysfonction systolique VD"),
           ("Severe aortic regurgitation", "Insuffisance aortique sévère")]


@pytest.mark.parametrize("measured", [None, LOW_EF], ids=["no SR", "SR"])
@pytest.mark.parametrize("broken,complete", [
    ("build_conclusion", True), ("ai_rows", True), ("ai_findings", False), ("load_config", False)])
def test_a_report_that_fails_lists_what_the_ai_flagged(monkeypatch, broken, complete, measured):
    from utils import echo_report
    monkeypatch.setattr(echo_report, broken, _raise)
    data, page = _predict(monkeypatch, _finding(), measured, "female")
    # Null, as before 0.1.11: a reader that does not know the new field finds no report, not an empty one.
    assert data["structuredReport"] is None
    failed = data["reportNotAssessed"]
    assert failed["text"] == NOT_ASSESSED and failed["complete"] is complete
    assert page.index(NOT_ASSESSED["en"]) < page.index("Flagged by the AI") < page.index("Signalé par l'IA".replace("'", "&#x27;"))
    names = FLAGGED if broken != "load_config" else [("rv systolic dysfunction",) * 2, ("aortic regurgitation grade: severe",) * 2]
    for k, (en, fr) in enumerate(names):
        assert en in failed["aiFlagged"][k]["en"] and fr in failed["aiFlagged"][k]["fr"]
        assert en in page and fr in page
    assert len(failed["aiFlagged"]) == 2
    assert ("may be incomplete" in page and "peut être incomplète" in page) is not complete
    assert "No significant" not in page and "Aucune anomalie" not in page
    monkeypatch.undo()  # the report code works again: the page stays the one of the prediction
    assert _drawn({"result": data}) == page


def test_results_that_no_rule_reads_store_no_report(monkeypatch):
    predictions = {**_finding(), "allHeads": {}}
    data, page = _predict(monkeypatch, predictions)
    assert data["structuredReport"] is None and data["reportNotAssessed"]["text"] == NOT_ASSESSED
    assert NOT_ASSESSED["fr"].replace("'", "&#x27;") in page and "Flagged by the AI" not in page


@pytest.mark.parametrize("name", ["normal, no measurement", "AI finding, no measurement", "not run, no measurement"])
def test_a_report_that_works_has_no_not_assessed_field(monkeypatch, name):
    data, _ = _predict(monkeypatch, _case(name)["result"]["predictions"])
    assert data["structuredReport"]["conclusionSources"] and data["reportNotAssessed"] is None


@pytest.mark.parametrize("value", [None, {}, "x", {"text": NOT_ASSESSED, "aiFlagged": [{"en": "x"}], "complete": True}])
def test_a_new_result_that_lost_its_report_is_refused(monkeypatch, value):
    import main
    data, _ = _predict(monkeypatch, _finding())
    with pytest.raises(main.ResultError):
        _drawn({"result": {**data, "structuredReport": None, "reportNotAssessed": value}})


def test_the_predict_response_keeps_the_not_assessed_field():
    from utils.http_utils import JsonPredictionResponse
    body = JsonPredictionResponse(predictions={}, reportNotAssessed={"complete": True}, modelRecommendations=None).model_dump()
    assert body["reportNotAssessed"] == {"complete": True} and body["structuredReport"] is None


def test_measurements_that_break_the_report_do_not_hide_an_ai_finding(monkeypatch):
    from utils import echo_report
    real = echo_report.measured_findings

    def broken(measured, *args):
        if measured is not None:
            raise ValueError("broken")
        return real(measured, *args)

    monkeypatch.setattr(echo_report, "measured_findings", broken)
    data, page = _predict(monkeypatch, _case("AI finding, no measurement")["result"]["predictions"], LOW_EF)
    line = "Ventricule droit — Dysfonction systolique VD (estimation IA, 90 %, seuil 10 %)"
    assert [i["line"]["fr"] for i in data["structuredReport"]["conclusion"]] == [line] and line in page


@pytest.mark.parametrize("instances,code", [
    (["tee"], "TEE_NOT_SUPPORTED"), (["tee", "sr"], "TEE_NOT_SUPPORTED"), (["sr", "tee"], "TEE_NOT_SUPPORTED"),
    (["sr"], "NO_VIDEO_CLIPS"), (["tee", "still"], "NO_VIDEO_CLIPS")])
def test_an_sr_does_not_change_why_a_study_is_skipped(monkeypatch, instances, code):
    import logic
    from pydicom.dataset import Dataset

    def dataset(kind):
        ds = Dataset()
        ds.Modality = "SR" if kind == "sr" else "US"
        if kind != "sr":
            ds.Rows, ds.NumberOfFrames = 8, 1 if kind == "still" else 20
        if kind == "tee":
            ds.StudyDescription = "ETO"
        return ds

    service = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    monkeypatch.setitem(logic.CustomPredictionService.models, logic.MODEL_KEY, None)
    monkeypatch.setattr(logic.CustomPredictionService, "default_selection", "multiframe", raising=False)
    monkeypatch.setattr(service, "_iter_instances", lambda request: [("1", k, k.encode()) for k in instances], raising=False)
    monkeypatch.setattr(logic, "read_dicom", lambda data, stop_before_pixels: dataset(data.read().decode()))

    class Request:
        additionalMetadata = None

    result = service._run_inference(Request())
    assert result["skipReason"] == code
    assert len(service._request_sr_datasets) == instances.count("sr")


def test_the_shared_report_files_are_those_of_panecho():
    other = ROOT.parent / "PanEcho"
    if not other.is_dir():
        pytest.skip("the PanEcho sources are not in this image")
    for name in ("utils/echo_report.py", "utils/html_parser.py", "data/echo_report_thresholds.json"):
        digests = {hashlib.sha256((root / name).read_bytes()).hexdigest() for root in (ROOT, other)}
        assert len(digests) == 1, name


def test_the_stored_thresholds_version_changes_so_no_earlier_release_vouches_for_this_one():
    info = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))
    assert "sameOutputsAs" not in info["provenance"]


def test_the_facts_name_the_thresholds_file_that_is_shipped():
    """A new thresholds file is stored in every result, so it comes with a new model version and its own changelog."""
    shipped = json.loads((ROOT / "data/echo_report_thresholds.json").read_text(encoding="utf-8"))["version"]
    version = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))["version"]
    facts = json.loads((ROOT / "data/model_facts.json").read_text(encoding="utf-8"))
    for lang in ("en", "fr"):
        changelogs = facts[lang]["Changelogs"]
        assert re.findall(r"20\d\d-\d\d-\d\d\.\d+", changelogs[version]) == [shipped], lang
        # No earlier release named it: a version is one build with one thresholds file.
        assert [v for v, text in changelogs.items() if shipped in text] == [version], lang
    assert f"version **{shipped}**" in (ROOT / "README.md").read_text(encoding="utf-8")
