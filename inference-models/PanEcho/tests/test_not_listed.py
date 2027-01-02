"""The conclusion does not hide a highlighted row (1.3.4), an estimate that no patient can have is not read, and
/inference/render-report draws the stored results of 1.3.3 and later. Invented values only, no patient data."""

import asyncio
import base64
import copy
import html
import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

from invented_result import CFG, stored_result  # noqa: E402
from corrupted_pages import KINDS, corrupted  # noqa: E402
from page_words import same_but_for_the_words  # noqa: E402
from report_mutations import AI_MAX, measured_values  # noqa: E402
from utils import echo_report as er  # noqa: E402
from utils.html_parser import HTMLParser  # noqa: E402

STORED_1_3_3 = json.loads((ROOT / "tests/fixtures/stored_reports_1.3.3.json").read_text(encoding="utf-8"))
NOT_LISTED = CFG["strings"]["abnormalNotRetained"]
MR = {"Mitral valve regurgitation": [0.05, 0.9, 0.05]}
ROOT_CM = "Transverse aortic root diameter"
# Highlighted, and no finding: a class of PanEcho, the pressure band, a normal class that the abnormal ones outweigh.
ROWS = {"Global longitudinal strain": 14.0, "RV systolic excursion velocity (RV S')": 7.0,
        "Right ventricular (RV) systolic pressure": 55.6, "RV size": [0.306, 0.223, 0.471]}


def report_of(measured=None, **changed):
    return er.build_report("PanEcho", stored_result(**changed), measured, None)


def last_line(report):
    return report["conclusion"][-1]["line"] if report["conclusion"] else None


@pytest.mark.parametrize("key", ROWS)
def test_the_conclusion_ends_with_the_sentence_when_a_highlighted_row_has_no_line(key):
    report = report_of(**MR, **{key: ROWS[key]})
    assert [item["concept"] for item in report["conclusion"]] == ["mr", er.NOT_LISTED]
    assert last_line(report) == report["conclusion"][-1]["text"] == NOT_LISTED
    assert report["noAbnormality"] is False and report["noAbnormalityText"] is None
    page = HTMLParser.generate_detection_results({"report": report, "modelLabel": "PanEcho"})
    assert all(html.escape(text) in page for text in report["conclusion"][-1]["detail"].values())


def test_a_note_without_a_line_gives_the_sentence_too():
    report = report_of(measured_values(), **MR, **{"Left ventricular (LV) ejection fraction": 30.0})
    assert any(section["notes"] for section in report["sections"]) and last_line(report) == NOT_LISTED


def test_a_highlighted_row_alone_keeps_the_sentence_where_it_was():
    report = report_of(**{"Global longitudinal strain": 14.0})
    assert report["conclusion"] == [] and report["noAbnormality"] is False and report["noAbnormalityText"] == NOT_LISTED


EF, RVSP = "Left ventricular (LV) ejection fraction", "Right ventricular (RV) systolic pressure"
SYSTOLIC, SIZE, TAPSE = "LV systolic function", "LV size", "Tricuspid annular plane systolic excursion"


def classes(key, name):
    """The probabilities that give this class."""
    return [0.9 if one == name else 0.05 for one in next(rule for rule in CFG["aiRules"]["PanEcho"] if rule["key"] == key)["classes"]]


REDUCED = {SYSTOLIC: classes(SYSTOLIC, "Mildly Decreased")}
VERY_REDUCED = {SYSTOLIC: classes(SYSTOLIC, "Moderately|Severely Decreased")}
DILATED = {SIZE: classes(SIZE, "Moderately|Severely Increased")}
NAMES_WORSE = {SYSTOLIC: [{"Mildly Decreased": 0.55, "Moderately|Severely Decreased": 0.2}.get(one, 0.25) for one in next(
    rule for rule in CFG["aiRules"]["PanEcho"] if rule["key"] == SYSTOLIC)["classes"]]}
DOUBTFUL = [{"Normal|Hyperdynamic": 0.45, "Mildly Decreased": 0.4}.get(one, 0.15) for one in next(
    rule for rule in CFG["aiRules"]["PanEcho"] if rule["key"] == SYSTOLIC)["classes"]]
# (the abnormal AI outputs, the measured values that are not normal, whether the sentence is said).
CASES = {
    "one output, its own line": ({EF: 25.0}, None, False),
    "a second output, the same abnormality": ({**VERY_REDUCED, EF: 25.0}, None, False),
    "a second output, a milder grade": ({**VERY_REDUCED, EF: 45.0}, None, False),
    "a second output, a worse grade": ({**REDUCED, EF: 25.0}, None, True),
    "a second output, another abnormality": ({"LV diastolic function": classes("LV diastolic function", "Moderate|Severe"), "E/e' ratio": 18.0}, None, True),
    "a mild class whose text names worse, and a severe number": ({**NAMES_WORSE, EF: 25.0}, None, True),
    "a mild class whose text names worse, and a moderate number": ({**NAMES_WORSE, EF: 35.0}, None, True),
    "a mild class whose text names worse, and a mild number": ({**NAMES_WORSE, EF: 45.0}, None, False),
    "a mild class whose text names worse, alone": (NAMES_WORSE, None, False),
    "a mild class whose text names worse, beside a mild measured line": (NAMES_WORSE, {"lvef": 45.0}, True),
    "a mild class whose text names worse, beside a moderate measured line": (NAMES_WORSE, {"lvef": 35.0}, False),
    "a number above the normal range beside a reduced function": ({**REDUCED, EF: 75.0}, None, True),
    "a number above the normal range beside a reduced measured value": ({EF: 75.0}, {"lvef": 35.0}, True),
    "TAPSE beside the RV systolic function": ({"RV systolic function": 0.01, TAPSE: 1.1}, None, False),
    "a measured line, the same grade": ({EF: 25.0}, {"lvef": 26.0}, False),
    "a measured line, a worse grade than the AI": ({EF: 45.0}, {"lvef": 26.0}, False),
    "a measured line, a milder grade than the AI": ({EF: 25.0}, {"lvef": 45.0}, True),
    "a measured line for a class": (VERY_REDUCED, {"lvef": 35.0}, False),
    "a measured mild line for a class that is worse": (VERY_REDUCED, {"lvef": 45.0}, True),
    "a measured line of another quantity": (DILATED, {"lvef": 26.0}, True),
    "the AI is overruled": ({EF: 25.0}, {}, True),
    "the AI is overruled beside another line": ({EF: 25.0, **MR}, {}, True),
    "its quantity is normal and another one is not": ({TAPSE: 1.1}, {"sPrime": 7.0}, True),
    "S' beside a measured line": ({"RV systolic excursion velocity (RV S')": 7.0}, {"sPrime": 7.0}, False),
    "a measured high E/e'": ({"E/e' ratio": 18.0}, {"eOverEPrime": 18.0}, False),
    "a pressure beside a gradient, both mild": ({RVSP: 40.0}, {"tr": 45.0}, False),
    "a pressure beside a gradient, both moderate": ({RVSP: 55.0}, {"tr": 55.0}, False),
    "a moderate pressure beside a mild gradient": ({RVSP: 55.0}, {"tr": 45.0}, True),
    "a severe pressure beside a gradient": ({RVSP: 65.0}, {"tr": 55.0}, True),
    "a pressure beside the gradient of the AI": ({RVSP: 40.0, "Tricuspid valve peak gradient": 45.0}, None, False),
    "a severe pressure beside the gradient of the AI": ({RVSP: 65.0, "Tricuspid valve peak gradient": 45.0}, None, True),
    "a mild pressure without a gradient": ({RVSP: 36.0, **MR}, None, True),
    "a strain": ({"Global longitudinal strain": 14.0, **MR}, None, True),
    "a doubtful normal class without a line": ({SIZE: [0.4, 0.15, 0.45], **MR}, None, True),
    "a doubtful normal class beside its measured line": ({SYSTOLIC: DOUBTFUL}, {"lvef": 45.0}, False),
    "a doubtful normal class beside a normal measured value": ({SYSTOLIC: DOUBTFUL}, {}, True),
}


@pytest.mark.parametrize("name", CASES)
def test_the_sentence_is_said_only_for_a_row_that_no_line_represents(name):
    changed, values, said = CASES[name]
    report = report_of(None if values is None else measured_values(**values), **changed)
    marked = [row["key"] for section in report["sections"] for row in section["ai"] if row["flagged"]]
    assert marked and set(changed) <= set(marked)
    concepts = [item["concept"] for item in report["conclusion"]]
    assert (er.NOT_LISTED in concepts or report["noAbnormalityText"] == NOT_LISTED) is said
    assert er.NOT_LISTED not in concepts[:-1] and (concepts or said)


GLS = "Global longitudinal strain"
# Around every cut, as displayed: (output, value, the lowest grade of a line that represents its row).
BOUNDARIES = [(RVSP, value, grade) for value, grade in (
    (35.04, 1), (35.5, 1), (45.0, 1), (45.94, 1), (45.95, 2), (45.96, 2), (45.99, 2), (46.0, 2), (60.0, 2), (60.04, 2), (60.5, 2), (60.94, 2),
    (60.96, 3), (61.0, 3), (90.0, 3))] + [(GLS, value, grade) for value, grade in (
        (15.95, 1), (15.0, 1), (14.0, 1), (13.96, 1), (13.94, 2), (13.9, 2), (10.0, 2), (9.96, 2), (9.94, 3), (9.9, 3), (5.0, 3))]


@pytest.mark.parametrize("key,value,grade", BOUNDARIES)
def test_the_grade_of_a_number_has_no_gap(key, value, grade):
    assert er.number_grade(key, value, CFG) == grade
    if key == RVSP:
        for gradient, line in ((40.0, 1), (55.0, 2)):
            for measured, changed in ((measured_values(tr=gradient), {}), (None, {"Tricuspid valve peak gradient": gradient})):
                report = report_of(measured, **{key: value}, **changed)
                assert (er.NOT_LISTED in [item["concept"] for item in report["conclusion"]]) is (grade > line)


def test_the_grade_of_a_number_never_falls_when_the_number_gets_worse():
    """In steps of 0.01 over the whole range of every highlighted number; 1 where only the class of the model says it."""
    for key, first, last in ((RVSP, 0, 200), (GLS, 40, 0), (EF, 72, 0), (TAPSE, 5, 0), ("RV systolic excursion velocity (RV S')", 40, 0),
                             ("E/e' ratio", 0, 60), ("Tricuspid valve peak gradient", 0, 200)):
        step = 1 if last > first else -1
        found = [er.number_grade(key, value / 100, CFG) for value in range(first * 100, last * 100 + step, step)]
        assert found == sorted(found) and min(found) == 1, key
        shown = {}
        for value, grade in zip(range(first * 100, last * 100 + step, step), found):
            assert shown.setdefault(f"{value / 100:.1f}", grade) == grade, (key, value)  # one grade for one displayed number
    # The classes that the model writes have the same grades.
    grades = {"Mildly": 1, "Mild": 1, "Moderately": 2, "Moderate": 2, "Severely": 3, "Severe": 3}
    for key in (RVSP, GLS):
        for word in CFG["numberTexts"][key]["words"]:
            if word["word"].split()[0] in grades:
                assert {er.number_grade(key, word[edge], CFG) for edge in ("min", "max") if edge in word} == {grades[word["word"].split()[0]]}


def test_every_output_and_rule_has_a_grade():
    grades = CFG["conclusionGrades"]
    assert {rule["id"]: len(rule.get("labels") or rule["gradeLabels"]) for rule in CFG["measuredRules"]} == {
        name: len(levels) for name, levels in grades["measured"].items()}
    words = ("moderate", "severe", "grade_ii", "Significant")
    for family in ("PanEcho", "EchoAlign"):
        for rule in CFG["aiRules"][family]:
            named = rule.get("positive") or rule.get("positiveLabels") or [rule.get("positiveLabel") or ""]
            for name in named:
                worse = any(word.casefold() in name.casefold() for word in words) and "mild" not in name.casefold()  # else any grade
                assert name == "" or (grades["ai"][family].get(rule["key"], {}).get(name, [1, 1])[0] > 1) is worse, (rule["key"], name)


@pytest.mark.parametrize("changed", [{}, MR, {"Left ventricular (LV) ejection fraction": 30.0}])
def test_the_sentence_is_not_said_when_every_highlighted_row_has_a_line(changed):
    assert er.NOT_LISTED not in [item["concept"] for item in report_of(**changed)["conclusion"]]


@pytest.mark.parametrize("value", [8.1, 20.0])
def test_an_aortic_root_that_no_patient_can_have_is_not_a_finding(value):
    for more in ({}, MR):
        report = report_of(**more, **{ROOT_CM: value})
        assert [(item["source"], item["quantity"], item["value"]) for item in report["impossibleValues"]] == [("ai", "aorticRoot", value)]
        assert report["noAbnormality"] is False and "aorticRoot" not in [item["concept"] for item in report["conclusion"]]
        assert ROOT_CM not in json.dumps([row for section in report["sections"] for row in section["ai"]])
        assert "impossible value left out" in (report["noAbnormalityText"] or report["incompleteText"])["en"]


def test_every_estimate_has_a_highest_value():
    quantities = CFG["plausibleRanges"]["quantities"]
    assert {key: most for key, most in CFG["plausibleRanges"]["aiMax"].items() if key != "comment"} == AI_MAX
    assert all(quantities[key]["max"] > most for key, most in AI_MAX.items())
    for family in CFG["plausibleRanges"]["ai"].values():
        for quantity in family.values():
            most = min(AI_MAX.get(quantity, 1e9), quantities[quantity]["max"])
            limit = {"cm": 12, "m/s": 8, "mmHg": 256 if quantity == "avPeakGradient" else 200, "%": 100}.get(quantities[quantity]["unit"])
            assert limit is None or most <= limit, quantity


# ------------------------------------------------------------------------------------------- render-report


def _post(body, query=b""):
    import main
    sent = []

    async def receive():
        return {"type": "http.request", "body": body if isinstance(body, bytes) else json.dumps(body).encode(), "more_body": False}

    async def send(message):
        sent.append(message)

    scope = {"type": "http", "asgi": {"version": "3.0"}, "http_version": "1.1", "method": "POST", "scheme": "http", "path": "/inference/render-report",
             "raw_path": b"/inference/render-report", "root_path": "", "query_string": query, "headers": [(b"content-type", b"application/json")],
             "client": ("test", 1), "server": ("test", 80), "state": {}}
    asyncio.run(main.app(scope, receive, send))
    answer = json.loads(b"".join(message.get("body", b"") for message in sent))
    page = (answer.get("data") or {}).get("htmlBase64")
    return sent[0]["status"], base64.b64decode(page).decode("utf-8") if page else answer.get("message")


def as_stored(measured=None, **changed):
    result = stored_result(**changed)
    report = er.build_report("PanEcho", result, measured, None)
    return json.loads(json.dumps({**result, "diagnosis": json.dumps(result["diagnosis"]), "structuredReport": report, "reportNotAssessed": None}))


def test_the_gateway_is_told_that_the_model_draws_its_report():
    info = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))
    assert info["capabilities"] == {"renderReport": True}


@pytest.mark.parametrize("measured", [None, measured_values()], ids=["no SR", "SR"])
@pytest.mark.parametrize("changed", [{}, {**MR, **ROWS}, {ROOT_CM: 20.0}], ids=["normal", "highlighted", "impossible"])
def test_a_stored_result_is_drawn_as_the_page_of_its_prediction(changed, measured):
    result = as_stored(measured, **changed)
    assert _post({"result": result}, b"language=fr") == (
        200, HTMLParser.generate_detection_results({"report": result["structuredReport"], "modelLabel": "PanEcho"}))


def _stored_page(case):
    """The page of 1.3.3; the note was drawn as a finding until 1.3.4."""
    before = case["page"]
    for lang, text in (("", NOT_LISTED["en"]), (' lang="fr"', NOT_LISTED["fr"])):
        before = before.replace(f"<ul{lang}><li>{html.escape(text)}</li></ul>", f"<p{lang}><em>{html.escape(text)}</em></p>")
    return before


@pytest.mark.parametrize("case", STORED_1_3_3, ids=lambda case: case["name"])
def test_a_result_stored_by_1_3_3_is_drawn_as_it_was(case):
    status, page = _post({"result": case["result"]})
    assert status == 200
    if case["name"] == "an aortic root of 9 cm":
        assert "aneurysm" in case["page"] and "aneurysm" not in page and "impossible value left out: Aortic root 9 cm" in page
    else:
        assert same_but_for_the_words(page, _stored_page(case))


def test_one_fault_in_one_row_is_seen_in_the_page_of_a_stored_result():
    """A wrong number, sign, unit or margin, a value or a highlight beside another label, a reassuring class: each on its own."""
    seen, missed = set(), []
    for case in (case for case in STORED_1_3_3 if case["name"] != "an aortic root of 9 cm"):
        page, before = _post({"result": case["result"]})[1], _stored_page(case)
        assert same_but_for_the_words(page, before)
        for kind, label, fault in corrupted(page):
            seen.add(kind)
            if same_but_for_the_words(fault, before):
                missed.append((kind, label))
    assert missed == [] and seen >= KINDS - {"less than"}  # no stored percentage of PanEcho is under 1 %


def test_a_result_that_is_damaged_or_older_is_refused():
    good = as_stored(**MR)
    damaged = copy.deepcopy(good)
    damaged["structuredReport"]["conclusion"].pop()
    other = copy.deepcopy(good)
    other["predictions"]["Global longitudinal strain"] = 3.0
    older = copy.deepcopy(good)
    older["structuredReport"]["thresholdsVersion"] = "2026-12-25.1"
    for result in (damaged, other, older, {**good, "structuredReport": None}, {"diagnosis": "{}", "predictions": {}}, None):
        assert _post({"result": result})[0] == 422
    assert _post(b"{")[0] == 422 and _post(b" " * (4 * 2**20 + 1))[0] == 413


def test_a_result_without_a_report_says_that_nothing_was_assessed():
    result = {**as_stored(), "structuredReport": None}
    result["reportNotAssessed"] = json.loads(json.dumps(er.not_assessed("PanEcho", result, None)))
    status, page = _post({"result": result})
    assert status == 200 and er.NOT_ASSESSED["en"] in page and "No significant" not in page


@pytest.mark.parametrize("measured", [None, measured_values()], ids=["no SR", "SR"])
def test_a_stored_report_of_another_model_or_of_nothing_is_refused(measured):
    for predictions in ({"CAD": 0.9}, *([] if measured else [{}])):
        outputs = {"predictions": predictions, "diagnosis": "{}"}
        report = json.loads(json.dumps(er.build_report("PanEcho", outputs, measured)))
        assert _post({"result": {**outputs, "structuredReport": report, "reportNotAssessed": None}})[0] == 422


def test_a_stored_result_with_a_foreign_probability_is_refused():
    good = as_stored()
    assert _post({"result": good})[0] == 200 and er.foreign_outputs("PanEcho", good, CFG) is False
    for change in ({"binaryProbabilities": {**good["binaryProbabilities"], "CAD": 0.99}}, {"binaryProbabilities": ["CAD"]}, {"predictions": 123}):
        assert er.foreign_outputs("PanEcho", {**good, **change}, CFG) is True
        assert _post({"result": {**good, **change}})[0] == 422


SKIPS = {"NO_VIDEO_CLIPS": 0, "TEE_NOT_SUPPORTED": 12, "NO_STANDARD_TTE_VIEWS": 7}


def skipped(code="NO_STANDARD_TTE_VIEWS", **selection):
    from logic import CustomPredictionService as PredictionService
    chosen = {"status": "skipped", "skipReason": code, "totalClips": SKIPS.get(str(code), 3), "clipsUsed": 0, **selection}
    try:
        return PredictionService._skipped_json(PredictionService.__new__(PredictionService), chosen)
    except (KeyError, TypeError):
        return {"diagnosis": "{}", "predictions": {}, "viewSelection": chosen}


def model_error(where="_run_inference"):
    text = f"Error in {where}"
    return {"diagnosis": text, "predictions": {}, "modelRecommendations": {"en": text, "fr": f"Erreur dans {where}", "presentable": True},
            **({"viewSelection": {"status": "used", "skipReason": None, "totalClips": 4, "clipsUsed": 4}} if where == "_run_inference" else {})}


def failed_report(flagged=(), complete=False, **result):
    return {**result, "reportNotAssessed": {"text": er.NOT_ASSESSED, "aiFlagged": [{"en": text, "fr": text} for text in flagged], "complete": complete}}


@pytest.mark.parametrize("code", SKIPS)
def test_a_skipped_study_is_drawn_as_the_page_of_its_prediction(code):
    from logic import CustomPredictionService as PredictionService
    result = skipped(code)
    page = PredictionService._skipped_html(PredictionService.__new__(PredictionService), result["viewSelection"])["htmlBase64"]
    assert _post({"result": result}) == (200, base64.b64decode(page).decode("utf-8"))


@pytest.mark.parametrize("where", ["_handle_json_output", "_run_inference", "postprocess_predictions"])
def test_an_error_of_the_model_is_drawn_as_not_assessed(where):
    from utils.html_parser import not_assessed_page
    assert _post({"result": model_error(where)}) == (200, not_assessed_page("PanEcho"))


ECHOALIGN = {"allHeads": {"aortic_stenosis_classification": {"type": "classification", "probability": 0.9, "threshold": 0.0177, "called": True},
                          "ejection_fraction": {"type": "regression", "value": 25.0, "unit": "%"}}, "keyHeads": {}, "summary": {}}
REFUSED = {
    "a count of clips that is a text": skipped(totalClips="0 (No significant abnormality detected)"),
    "a count of clips that is a yes/no": skipped(totalClips=True),
    "a count of clips below 0": skipped(totalClips=-1),
    "no count of clips": skipped(totalClips=None),
    "none of 0 clips": skipped(totalClips=0),
    "a reason that is not of PanEcho": skipped("NO_ELIGIBLE_CLIPS"),
    "a reason that is a list": skipped(["TEE_NOT_SUPPORTED"]),
    "a skipped study that was used": skipped(status="used"),
    "a skipped study with clips": skipped(clipsUsed=12),
    "a skipped study with a finding": {**skipped(), "diagnosis": json.dumps({"Mitral valve regurgitation": "Moderate|Severe"})},
    "a skipped study with a screening": {**skipped(), "asScreening": {"pSevere": 0.9}},
    "a skipped study with a probability": {**skipped(), "binaryProbabilities": {"Mitral valve stenosis": 0.01}},
    "a skipped study with another text": {**skipped(), "modelRecommendations": {"en": "Normal exam", "fr": "Examen normal", "presentable": True}},
    "a skipped study of EchoAlign": {"diagnosis": "Not run", "predictions": {"skipReason": "TEE_NOT_SUPPORTED", "allHeads": {}, "keyHeads": {}, "summary": {}}},
    "a skipped study with a report that failed": failed_report(**skipped()),
    "an error of another model": {**model_error(), "diagnosis": "Error in CathEF"},
    "an error with more text": {**model_error(), "diagnosis": "Error in _run_inference: normal"},
    "an error with a screening": {**model_error(), "asScreening": {"pSevere": 0.95}},
    "an error with a probability": {**model_error(), "binaryProbabilities": {"Mitral valve stenosis": 0.9}},
    "an error with a reason to skip": {**model_error(), "viewSelection": skipped()["viewSelection"]},
    "an error with another text": {**model_error(), "modelRecommendations": {"en": "Normal exam", "fr": "Examen normal"}},
    "EchoAlign": failed_report(predictions=ECHOALIGN, diagnosis="AS grade severe"),
    "EchoAlign without a report": {"predictions": ECHOALIGN, "diagnosis": "AS grade severe"},
    "no output": failed_report(),
    "no diagnosis": failed_report(predictions={EF: 25.0}),
    "empty outputs": failed_report(predictions={}, diagnosis="{}"),
    "the outputs of another model": failed_report(["CAD: Negative, low risk"], predictions={"CAD": 0.1}, diagnosis=json.dumps({"CAD": "Negative, low risk"})),
    "a label of another model": failed_report(["CAD: Negative, low risk"], predictions={EF: 25.0}, diagnosis=json.dumps({"CAD": "Negative, low risk"})),
    "a class that is not of PanEcho": failed_report(["LV size: Negative, low risk"], predictions={"LV size": [0.1, 0.8, 0.1]}, diagnosis=json.dumps({"LV size": "Negative, low risk"})),
    "a number with another text": failed_report([f"{EF}: 25.0 % (low risk)"], predictions={EF: 25.0}, diagnosis=json.dumps({EF: "25.0 % (low risk)"})),
    "a list of findings with a text": failed_report(["Low risk"], predictions={EF: 25.0}, diagnosis=json.dumps({EF: "25.0 % (Severely Abnormal)"})),
}


@pytest.mark.parametrize("name", REFUSED)
def test_a_result_that_is_of_another_model_or_was_changed_is_refused(name):
    status, message = _post({"result": REFUSED[name]})
    assert status == 422 and "<html" not in message and not er.reassures(message)


def test_a_result_that_says_that_it_was_read_in_full_is_refused_when_a_part_is_missing():
    whole = {**as_stored(**{EF: 25.0}), "structuredReport": None}
    listed = json.loads(json.dumps(er.not_assessed("PanEcho", whole, None)))
    assert _post({"result": {**whole, "reportNotAssessed": listed}})[0] == 200
    for changed in ({**listed, "aiFlagged": []}, {**listed, "text": {"en": "Normal", "fr": "Normal"}}, {**listed, "complete": 1}):
        assert _post({"result": {**whole, "reportNotAssessed": changed}})[0] == 422
    partial = {**whole, "predictions": {k: v for k, v in whole["predictions"].items() if k != EF}}
    assert _post({"result": {**partial, "reportNotAssessed": listed}})[0] == 422


def test_the_calls_under_the_names_of_the_model_are_drawn(monkeypatch):
    """The thresholds file could not be read when the result was made."""
    result = {**as_stored(**MR, **ROWS, **{EF: 25.0}), "structuredReport": None}
    listed = er._flagged_without_thresholds("PanEcho", result)
    assert listed
    result["reportNotAssessed"] = {"text": er.NOT_ASSESSED, "aiFlagged": listed, "complete": False}
    status, page = _post({"result": result})
    assert status == 200 and "Severely Abnormal" in page and "No significant" not in page


def test_a_report_drawn_with_the_rules_of_today_has_their_version():
    case = next(case for case in STORED_1_3_3 if case["name"] == "an aortic root of 9 cm")
    page = _post({"result": case["result"]})[1]
    assert CFG["version"] in page and "2026-12-25.12" not in page
