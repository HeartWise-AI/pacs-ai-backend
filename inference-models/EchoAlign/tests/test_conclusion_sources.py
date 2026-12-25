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

from invented_heads import completed

ROOT = Path(__file__).resolve().parents[1]
STORED = json.loads((ROOT / "tests/fixtures/stored_reports_0.1.10.json").read_text(encoding="utf-8"))
AI_ONLY = {"en": "No significant abnormality detected (AI only)", "fr": "Aucune anomalie significative détectée (IA seule)"}
BOTH = {"en": "No significant abnormality detected (measured + AI)",
        "fr": "Aucune anomalie significative détectée (mesures + IA)"}


STORED_0_1_12 = json.loads((ROOT / "tests/fixtures/stored_reports_0.1.12.json").read_text(encoding="utf-8"))


def _case(name):
    return copy.deepcopy(next(case for case in STORED if case["name"] == name)["payload"])


def _drawn(payload):
    import main
    return main._render_stored_result(payload)


@pytest.mark.parametrize("case", STORED, ids=[c["name"] for c in STORED])
def test_a_result_stored_by_an_earlier_version_is_drawn_byte_for_byte_as_before(case):
    assert _drawn(copy.deepcopy(case["payload"])) == case["html"]


@pytest.mark.parametrize("case", STORED_0_1_12, ids=[c["name"] for c in STORED_0_1_12])
def test_a_result_stored_by_0_1_12_is_drawn_byte_for_byte_as_before(case):
    assert _drawn(copy.deepcopy(case["payload"])) == case["html"]


def _predict(monkeypatch, predictions, measured=None, sex=None):
    """The JSON and HTML answers of one prediction, without the network."""
    from logic import CustomPredictionService
    predictions = completed(predictions)  # the fixtures have two outputs only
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
    lambda r: r.update(noAbnormalityText={"en": "", "fr": " "}), lambda r: r.update(incompleteText={"en": "x"}),
    lambda r: r.update(conclusionSources={"measured": False, "ai": False}),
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
        "type": "ordinal", "grade": "severe", "probabilities": {"normal": 0.1, "trace": 0.0, "mild": 0.0, "moderate": 0.2, "severe": 0.7}}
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
    predictions = {**_finding(), "allHeads": {}, "keyHeads": {}}
    data, page = _predict(monkeypatch, predictions)
    assert data["structuredReport"] is None and data["reportNotAssessed"]["text"] == NOT_ASSESSED
    assert data["reportNotAssessed"]["complete"] is False and "may be incomplete" in page
    assert NOT_ASSESSED["fr"].replace("'", "&#x27;") in page and "Flagged by the AI" not in page


@pytest.mark.parametrize("name", ["normal, no measurement", "AI finding, no measurement", "not run, no measurement"])
def test_a_report_that_works_has_no_not_assessed_field(monkeypatch, name):
    data, _ = _predict(monkeypatch, _case(name)["result"]["predictions"])
    assert data["structuredReport"]["conclusionSources"] and data["reportNotAssessed"] is None


@pytest.mark.parametrize("value", [None, {}, "x", {"text": NOT_ASSESSED, "aiFlagged": [{"en": "x"}], "complete": True},
                                   {"text": {"en": "", "fr": ""}, "aiFlagged": [], "complete": True}])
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
    assert data["structuredReport"]["incompleteText"] == {
        "en": "Incomplete report: the measured values of the study were not read",
        "fr": "Rapport incomplet : les valeurs mesurées de l'étude n'ont pas été lues"}
    assert "Incomplete report: the measured values" in page and "Rapport incomplet" in page
    monkeypatch.undo()
    assert _drawn({"result": data}) == page


RV = {"type": "classification", "called": True, "probability": 0.9, "threshold": 0.1}


def test_the_key_heads_are_read_when_all_heads_is_empty(monkeypatch):
    data, page = _predict(monkeypatch, {**_finding(), "allHeads": {}, "keyHeads": {"rv_systolic_dysfunction": RV}})
    assert [i["line"]["en"] for i in data["structuredReport"]["conclusion"]] == [
        "Right ventricle — RV systolic dysfunction (AI estimate, 90 %, threshold 10 %)"]
    assert "Incomplete report: some AI results could not be read" in page


NORMAL_WORDS = ("No significant", "Aucune anomalie")
DAMAGED_SR = {
    "measurements": {"schema": "echo-sr-measurements/1", "measurements": 123},
    "summary": {"schema": "echo-sr-measurements/1", "asGrading": {"grade": "severe"}, "summary": ["x"]}}


@pytest.mark.parametrize("measured", DAMAGED_SR.values(), ids=DAMAGED_SR)
@pytest.mark.parametrize("name", ["AI finding, no measurement", "normal, no measurement"])
def test_an_earlier_result_with_damaged_measurements_is_not_drawn_as_normal(name, measured):
    page = _drawn({**_case(name), "measured": measured})
    assert not any(words in page for words in NORMAL_WORDS)
    if name.startswith("AI"):
        assert "RV systolic dysfunction (AI estimate, 90 %, threshold 10 %)" in page
    if measured.get("asGrading"):  # the grade is still read: it stays beside what is not
        assert "Severe aortic stenosis" in page and "Incomplete report: some measured values could not be read" in page
    elif name.startswith("AI"):
        assert "Incomplete report: the measured values of the study were not read" in page
    else:
        assert "Not assessed: the measured values of the study were not read" in page


@pytest.mark.parametrize("damage,text", [
    (lambda heads: heads.clear(), "Not assessed: this report could not interpret any result"),
    (lambda heads: heads.update(rv_systolic_dysfunction="x"), "Not assessed: some AI results could not be read"),
    (lambda heads: heads.update(rv_systolic_dysfunction={**RV, "called": "true"}), "Not assessed: some AI results could not be read"),
    (lambda heads: heads.update(ejection_fraction={"type": "regression", "value": None}), "Not assessed: some AI results could not be read"),
    (lambda heads: heads.update(aortic_regurgitation_grade={"type": "ordinal", "grade": None}), "Not assessed: some AI results could not be read"),
], ids=["no heads", "head lost", "called is text", "no value", "no grade"])
def test_an_earlier_result_with_damaged_heads_is_not_drawn_as_normal(damage, text):
    payload = _case("normal, no measurement")
    payload["result"]["predictions"]["keyHeads"] = {}
    damage(payload["result"]["predictions"]["allHeads"])
    page = _drawn(payload)
    assert text in page and not any(words in page for words in NORMAL_WORDS)


@pytest.mark.parametrize("damage", ["text", ["text"], {}, None, 0, "missing"], ids=repr)
@pytest.mark.parametrize("stored_by", ["0.1.10", "0.1.13"])
def test_the_normal_key_heads_alone_are_not_a_normal_exam(monkeypatch, stored_by, damage):
    """Every release since 0.1.0 stores allHeads next to keyHeads, so a result without it, or with something else in
    it, is damaged whatever its version: the few key heads say nothing of the others."""
    predictions = _case("normal, no measurement")["result"]["predictions"]
    predictions["keyHeads"] = {"ejection_fraction": {"type": "regression", "value": 61.0, "unit": "%"}}
    if damage == "missing":
        del predictions["allHeads"]
    else:
        predictions["allHeads"] = damage
    if stored_by == "0.1.10":
        page = _drawn({"result": {"predictions": predictions}})
    else:
        data, page = _predict(monkeypatch, predictions)
        assert data["structuredReport"]["noAbnormality"] is False
    assert "Not assessed: some AI results could not be read" in page
    assert not any(words in page for words in NORMAL_WORDS)


@pytest.mark.parametrize("case", STORED + STORED_0_1_12, ids=lambda case: case["name"])
def test_every_stored_result_has_all_heads(case):
    assert isinstance(case["payload"]["result"]["predictions"]["allHeads"], dict)


@pytest.mark.parametrize("value", ["x", ["x"], 1])
def test_a_structured_report_that_is_not_one_is_refused(value):
    import main
    payload = _case("normal, no measurement")
    payload["result"]["structuredReport"] = value
    with pytest.raises(main.ResultError):
        _drawn(payload)


def test_an_earlier_result_whose_report_code_fails_lists_the_ai_findings(monkeypatch):
    from utils import echo_report
    monkeypatch.setattr(echo_report, "build_conclusion", _raise)
    page = _drawn(_case("AI finding, no measurement"))
    assert NOT_ASSESSED["en"] in page and "RV systolic dysfunction" in page and not any(w in page for w in NORMAL_WORDS)


AGE_ONLY = {**_sr({}), "measurements": [{"site": "Unspecified", "measurement": "Subject Age", "value": 70.0, "unit": "a"}]}


def _too_large():
    import main

    class FakeRequest:
        headers = {"content-length": str(17 * 2**30)}

    return json.loads(asyncio.run(main.predict(FakeRequest())).body)["data"]


def test_a_study_refused_for_its_size_stores_its_report():
    data = _too_large()
    page = base64.b64decode(data.pop("htmlBase64")).decode("utf-8")
    report = data["structuredReport"]
    assert report["aiSkipped"]["code"] == "STUDY_TOO_LARGE" and report["noAbnormality"] is False
    assert data["reportNotAssessed"] is None
    assert report["noAbnormalityText"] == {
        "en": "Not assessed: the AI model did not run (study too large for this model) and the measured values of the study were not read",
        "fr": "Non évalué : le modèle IA n'a pas été exécuté (étude trop volumineuse pour ce modèle) et les valeurs mesurées de l'étude n'ont pas été lues"}
    assert report["noAbnormalityText"]["en"] in page
    assert _drawn({"result": data}) == page


@pytest.mark.parametrize("measured", [AVA_ONLY, AGE_ONLY, None], ids=["AVA alone", "age alone", "no SR"])
@pytest.mark.parametrize("stored_by", ["0.1.12", "0.1.13"])
def test_a_study_refused_for_its_size_is_never_redrawn_as_normal(stored_by, measured):
    data = _too_large()
    if stored_by == "0.1.12":  # had neither field
        del data["structuredReport"], data["reportNotAssessed"]
    page = _drawn({"result": data, "measured": measured})
    assert "Not assessed: the AI model did not run (study too large for this model)" in page
    assert not any(words in page for words in NORMAL_WORDS)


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


def test_an_sr_after_too_many_clips_is_still_read(monkeypatch):
    """Skipping at the first clip too many left the later SR out: "the study has no measured values"."""
    import logic
    from pydicom.dataset import Dataset

    def dataset(kind):
        ds = Dataset()
        ds.Modality = "SR" if kind == "sr" else "US"
        if kind == "clip":
            ds.Rows, ds.NumberOfFrames = 8, 20
        return ds

    service = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    monkeypatch.setattr(logic, "MAX_CLIPS", 1)
    monkeypatch.setitem(logic.CustomPredictionService.models, logic.MODEL_KEY, None)
    monkeypatch.setattr(logic.CustomPredictionService, "default_selection", "multiframe", raising=False)
    monkeypatch.setattr(logic.CustomPredictionService, "batch_size", 4, raising=False)
    monkeypatch.setattr(service, "_iter_instances", lambda request: [
        ("1", str(k), kind.encode()) for k, kind in enumerate(["clip", "clip", "sr"])], raising=False)
    monkeypatch.setattr(logic, "read_dicom", lambda data, stop_before_pixels: dataset(data.read().decode()))
    monkeypatch.setattr(logic, "load_echo", lambda path: None)
    monkeypatch.setattr(logic, "build_result_from_datasets", lambda datasets: SEVERE_AS)

    class Request:
        additionalMetadata = None

    data = asyncio.run(service._handle_json_output(Request()))
    assert data["predictions"]["skipReason"] == "STUDY_TOO_LARGE"
    assert [i["source"] for i in data["structuredReport"]["conclusion"]] == ["measured"]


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
