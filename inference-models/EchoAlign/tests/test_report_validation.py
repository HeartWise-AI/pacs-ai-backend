"""\"No significant abnormality" is said only of a result that is normal and says so everywhere. The fields of invented
EchoAlign results, of the measurements sent with them and of the stored report are damaged one, two and three at a time
(report_mutations.py), and the page that is returned is compared with what the numbers of the result say. No patient data."""

import asyncio
import copy
import itertools
import json
import signal
import threading
import time
import tracemalloc

import pytest

import main
from invented_heads import (CFG, CUTS, GRADES, KEY_HEADS, NOT_USED, UNITS, classification, diagnosis_of, every_head, ordinal, predictions_of,
                            regression, released, stored_predictions)
from logic import CustomPredictionService
from page_words import same_but_for_the_words
from report_mutations import (ABNORMAL, MISSING, as_earlier, at, damaged, every_damage, leaves_agree, measured_values, mixed, reassuring,
                              possible, some_damages, sr_result, still_the_normal_sr)
from utils import echo_report as er

RULES = {rule["key"]: rule for rule in CFG["aiRules"]["EchoAlign"]}
NOT_READ = "Not assessed: some AI results could not be read"
USED = [key for key in every_head() if key not in NOT_USED]
# What each number is an estimate of, written here again (plausibleRanges.ai).
QUANTITIES = {"ejection_fraction": "lvef", "rvsp": "rvsp", "pa_pressure": "paPressure", "lavi": "laviReported", "transaortic_mean_gradient": "avMeanGradient",
              "transaortic_peak_gradient": "avPeakGradient", "transaortic_peak_velocity": "avVmax", "aortic_root_dimension": "aorticRoot"}


def answer(measured=None, heads=None, normal=True):
    """A stored result of this version: the data object of a JSON-mode prediction."""
    predictions = predictions_of(heads or every_head(normal))
    return json.loads(json.dumps({
        "predictions": predictions, "diagnosis": diagnosis_of(predictions), "modelRecommendations": {"en": "x", "fr": "x"},
        "structuredReport": CustomPredictionService.structured_report(predictions, measured), "reportNotAssessed": None}))


def without_report(stored):
    return {key: value for key, value in stored.items() if key not in ("structuredReport", "reportNotAssessed")}


def page(payload):
    """What /inference/render-report returns: the page, or "refused" (422)."""
    try:
        return main._render_stored_result(payload)
    except main.ResultError:
        return "refused"


def ai_is_normal(result, consistent_only=False):
    """Whether the outputs are complete, equal to their copies and normal, calculated without the code of the report."""
    try:
        heads = result["predictions"]["allHeads"]
        again = {}
        for key in USED:
            head = heads[key]
            if key in GRADES:
                chances = [head["probabilities"][grade] for grade in GRADES[key]]
                if min(chances) < 0 or abs(sum(chances) - 1) > 3e-4 or len(head["probabilities"]) != len(chances):
                    return False
                again[key] = ordinal(key, chances=chances)
            elif key in UNITS:
                again[key] = regression(key, head["value"])
                if isinstance(head["value"], bool) or not possible(QUANTITIES[key], head["value"]):
                    return False
            else:
                again[key] = classification(key, probability=head["probability"])
                if isinstance(head["probability"], bool) or not 0 <= head["probability"] <= 1:
                    return False
            if set(head) != set(again[key]):
                return False
        whole = predictions_of({**again, **{key: classification(key) for key in NOT_USED}})
        stored = {key: value for key, value in result["predictions"].items() if key in ("summary", "keyHeads")}
        for copies in (stored, whole):  # an output that the report does not use says nothing about it
            if isinstance(copies.get("keyHeads"), dict):
                copies["keyHeads"] = {key: head for key, head in copies["keyHeads"].items() if key not in NOT_USED}
        clips = result["predictions"].get("clipsUsed", 1)
        return (all(leaves_agree(heads[key], again[key]) for key in USED) and leaves_agree(stored, whole)
                and all(key in heads for key in stored.get("keyHeads", {}) if key in USED)
                and result.get("diagnosis", diagnosis_of(whole)) == diagnosis_of(whole)
                and isinstance(clips, int) and not isinstance(clips, bool) and clips > 0
                and not result["predictions"].get("skipReason") and (consistent_only or
                all(again[key]["grade"] not in RULES[key]["positive"] for key in GRADES if key in RULES)
                and again["aortic_stenosis_grade"]["grade"] in ("normal", "mild")
                and not any(again[key]["called"] for key in RULES if RULES[key]["kind"] == "classification")
                and 50 <= round(again["ejection_fraction"]["value"]) <= 100))
    except (KeyError, TypeError, ValueError, AttributeError, OverflowError, IndexError):
        return False


def check(problems, count, name):
    print(f"\nEchoAlign, {name}: {count} damaged inputs, {len(problems)} wrong")
    assert not problems, f"{len(problems)} of {count}, such as {[str(p)[:300] for p in problems[:8]]}"


def run(name, cases, draw, allowed):
    problems, count = [], 0
    for changes, value in cases:
        count += 1
        if reassuring(draw(value)) and not allowed(value):
            problems.append(changes)
    check(problems, count, name)


def test_the_invented_exams():
    normal, abnormal = answer(), answer(normal=False)
    assert ai_is_normal(normal) and not ai_is_normal(abnormal) and still_the_normal_sr(measured_values()) and not still_the_normal_sr(measured_values(**ABNORMAL))
    assert reassuring(page({"result": normal})) and not reassuring(page({"result": abnormal}))
    assert set(RULES) <= set(USED) and len(abnormal["structuredReport"]["conclusion"]) > 15
    assert "No significant abnormality detected (measured + AI)" in page({"result": without_report(normal), "measured": measured_values()})


# The damages of an input that has no stored report (0.1.10 and earlier) and of the prediction itself, on the final page.


def draw_prediction(value):
    said = {"diagnosis": value["diagnosis"]} if isinstance(value, dict) and "diagnosis" in value else {}
    predictions = value.get("predictions") if isinstance(value, dict) else value
    if not isinstance(predictions, dict):
        return json.dumps(er.build_report("EchoAlign", value, None, None))
    return CustomPredictionService.render_html(predictions, None, None, **said)


@pytest.mark.parametrize("draw", [draw_prediction, lambda value: page({"result": value}),
                                  lambda value: page({"result": value, "measured": measured_values()})],
                         ids=["prediction", "redrawn as 0.1.10", "redrawn as 0.1.10 with an SR"])
def test_property_one_damaged_field(draw):
    base, twin = without_report(answer()), without_report(answer(normal=False))
    # Up to 0.1.12 an output that the measured values overrule was a note in its section beside this sentence.
    run("one field", every_damage(base, twin), draw, lambda value: ai_is_normal(value) or ai_is_normal(value, consistent_only=True)
        and "discordant, the measured values prevail" in draw(value))


def test_property_two_or_three_damaged_fields():
    base, twin = without_report(answer()), without_report(answer(normal=False))
    run("two or three fields", some_damages(base, twin, 12000, 9261), draw_prediction, ai_is_normal)
    run("two or three fields, 0.1.10", some_damages(base, twin, 4000, 9262), lambda value: page({"result": value}), lambda value: ai_is_normal(value))


def copies_of(key):
    """Every field that says the same as this output."""
    heads = [("predictions", holder, key) for holder in ("allHeads", "keyHeads")]
    fields = [(*head, name) for head in heads for name in every_head()[key] if name != "type"]
    valve = key.replace("_grade", "")
    stenosis = ("predictions", "summary", "aorticStenosis")
    fields += {"aortic_stenosis_grade": [(*stenosis, name) for name in ("grade", "gradeProbabilities", "severeProbability")],
               "aortic_stenosis_classification": [(*stenosis, name) for name in ("moderateOrSevereProbability", "moderateOrSevereCalled")],
               "transaortic_peak_velocity": [(*stenosis, "avPeakVelocity")], "transaortic_mean_gradient": [(*stenosis, "meanGradient")],
               "ejection_fraction": [("predictions", "summary", "ejectionFraction")]}.get(key, [("predictions", "summary", "regurgitation", valve)])
    return [*fields, ("diagnosis",)]


def test_property_the_copies_of_one_output_from_two_exams():
    """Every way to have up to three fields of one output from an exam in which only this output is abnormal, and the
    other way round: each field is one that the model can store."""
    problems, count = [], 0
    for key in USED:
        changed = every_head(False)[key]
        base, twin = without_report(answer()), without_report(answer(heads=every_head(**{key: changed})))
        for first, second in ((base, twin), (twin, base)):
            for changes, value in mixed(first, second, copies_of(key)):
                count += 1
                if reassuring(draw_prediction(value)) and not ai_is_normal(value):
                    problems.append(changes)
    check(problems, count, "copies of one output")


# The measurements sent with a stored result.


def test_property_damaged_measurements():
    base, twin, result = measured_values(), measured_values(**ABNORMAL), without_report(answer())
    run("measurements, one field", every_damage(base, twin), lambda value: page({"result": result, "measured": value}), still_the_normal_sr)
    run("measurements, two or three", some_damages(base, twin, 4000, 9263), lambda value: page({"result": result, "measured": value}), still_the_normal_sr)


# The stored report, of this version and of 0.1.12, whose sentence does not speak of a result that was overruled.


def as_0_1_12(stored):
    return as_earlier(stored, "2026-12-25.1")


def same_report(value, base):
    """Whether the report still says what it said. Another sex, or another known version of the thresholds file, gives the
    same report for this exam. A measured row that is absent is another complete SR: nothing in the report says otherwise."""
    if not isinstance(value, dict) or set(value) != set(base):
        return False
    if not all(value[key] == base[key] for key in base if key not in ("sex", "sexUnknown", "thresholdsVersion", "sections")):
        return False

    def rows(report):
        # The site is not on the page (its section and its label are), nor is the code: here each measurement still has the
        # name that goes with it. Up to 0.1.12 the report did not store the body surface area: another volume of the left
        # atrium is another complete SR.
        earlier = base["thresholdsVersion"] != CFG["version"]
        return {section["id"]: [{key: part for key, part in row.items() if key not in ("site", "code") and not (
            earlier and key in ("value", "display") and row.get("measurement") == "Left Atrium Systolic Volume")} for row in section["measured"]]
            for section in report["sections"]}

    def others(report):
        return [{key: part for key, part in section.items() if key != "measured"} for section in report["sections"]]

    try:
        return others(value) == others(base) and all(row in rows(base)[name] for name, found in rows(value).items() for row in found)
    except (KeyError, TypeError):
        return False


@pytest.mark.parametrize("version", [lambda stored: stored, as_0_1_12], ids=["0.1.14", "0.1.12"])
@pytest.mark.parametrize("with_sr", [False, True], ids=["AI alone", "AI and SR"])
def test_property_a_damaged_stored_report(version, with_sr):
    base = version(answer(measured_values() if with_sr else None))
    twin = version(answer(measured_values(**ABNORMAL) if with_sr else None, normal=False))["structuredReport"]
    report = base["structuredReport"]
    assert reassuring(page({"result": base}))

    def draw(value):
        return page({"result": {**base, "structuredReport": value}})

    run("stored report, one field", every_damage(report, twin), draw, lambda value: same_report(value, report))
    run("stored report, two or three", some_damages(report, twin, 3000, 9264), draw, lambda value: same_report(value, report))


@pytest.mark.parametrize("with_sr", [False, True], ids=["AI alone", "AI and SR"])
def test_property_a_stored_report_and_its_result_damaged_together(with_sr):
    """The whole stored answer: the outputs, their copies and the report. Reassuring only when the outputs still are normal."""
    base, twin = answer(measured_values() if with_sr else None), answer(measured_values(**ABNORMAL) if with_sr else None, normal=False)
    run("stored answer", some_damages(base, twin, 6000, 9265), lambda value: page({"result": value}), ai_is_normal)


@pytest.mark.parametrize("change", [
    {"text": {"en": "No significant abnormality detected (AI only)", "fr": "Aucune anomalie significative détectée (IA seule)"}},
    {"aiFlagged": []}, {"aiFlagged": [{"en": "No significant abnormality detected", "fr": "x"}]}, {"text": {"en": "Normal", "fr": "Normal"}}])
def test_what_takes_the_place_of_a_report_is_drawn_only_as_it_was_written(change):
    stored = {**answer(normal=False), "structuredReport": None}
    failed = er.not_assessed("EchoAlign", stored)
    assert "Flagged by the AI" in page({"result": {**stored, "reportNotAssessed": failed}})
    assert page({"result": {**stored, "reportNotAssessed": {**failed, **change}}}) == "refused"


# ------------------------------------------------------------- the findings of the reviews, each with its own input


def report_of(heads, measured=None):
    return er.build_report("EchoAlign", {"predictions": predictions_of(heads)}, measured, None)


@pytest.mark.parametrize("key", sorted(GRADES))
def test_a_normal_grade_beside_severe_probabilities_is_not_read(key):
    head = {**ordinal(key, len(GRADES[key]) - 1), "grade": GRADES[key][0], "gradeIndex": 0}
    report = er.build_report("EchoAlign", {"predictions": {"allHeads": every_head(**{key: head})}}, None, None)
    drawn = json.dumps(report)
    assert er.conclusion_lines(report, "en") == [NOT_READ] and f'"{key}"' not in drawn
    if key == "aortic_stenosis_grade":
        screening = next(s["asScreening"] for s in report["sections"] if s["id"] == "av")
        assert screening["pSevere"] is None and screening["grade"] is None


@pytest.mark.parametrize("field,other", [("gradeIndex", 3), ("expectedGrade", 2.9), ("grade", "severe"), ("gradeIndex", 0.0), ("gradeIndex", False)])
def test_every_field_of_a_grade_agrees(field, other):
    head = {**ordinal("aortic_regurgitation_grade"), field: other}
    assert er.conclusion_lines(er.build_report("EchoAlign", {"predictions": {"allHeads": every_head(aortic_regurgitation_grade=head)}}), "en") == [NOT_READ]


@pytest.mark.parametrize("key", sorted(CUTS))
def test_a_grade_at_its_cut_is_read(key):
    """The model compares before it rounds: at a cut both grades are possible, and the stored one is right."""
    for number, cut in enumerate(CUTS[key]):
        for side in (0, 1):
            low = min(int(cut), len(CUTS[key]) - 1)
            chances = [0.0] * (len(CUTS[key]) + 1)
            chances[low], chances[low + 1] = round(1 - (cut - low), 4), round(cut - low, 4)
            head = {"type": "ordinal", "probabilities": dict(zip(GRADES[key], chances)), "expectedGrade": round(cut, 3),
                    "grade": GRADES[key][number + side], "gradeIndex": number + side}
            assert er._read_head(head, er._head_specs(CFG)[key], CFG, []) is not None
            assert er._read_head({**head, "grade": GRADES[key][number + side - 2], "gradeIndex": (number + side - 2) % len(GRADES[key])},
                                 er._head_specs(CFG)[key], CFG, []) is None


@pytest.mark.parametrize("change", [{"called": False, "probability": 0.9}, {"called": True, "probability": 0.01}, {"threshold": 0.95}, {"called": 1},
                                    {"probability": 1.5}, {"threshold": -0.2}])
def test_a_call_that_its_probability_or_the_released_threshold_contradicts_is_not_read(change):
    head = {**classification("rwma", change.get("called", False) is True), **change}
    report = er.build_report("EchoAlign", {"predictions": {"allHeads": every_head(rwma=head)}}, None, None)
    assert er.conclusion_lines(report, "en") == [NOT_READ] and "rwma" not in json.dumps(report)


@pytest.mark.parametrize("key", sorted(USED))
def test_an_output_that_is_missing_is_not_a_normal_output(key):
    heads = every_head()
    del heads[key]
    assert er.conclusion_lines(er.build_report("EchoAlign", {"predictions": {"allHeads": heads}}), "en") == [NOT_READ]


def test_a_stenosis_grade_that_the_classifier_does_not_call_is_highlighted_and_named():
    """The findings are those of the released classifier, as before. The grade is marked where it is shown."""
    predictions = stored_predictions(aortic_stenosis_grade=ordinal("aortic_stenosis_grade", 3))
    report = CustomPredictionService.structured_report(predictions)
    assert report["conclusion"] == [] and er.conclusion_lines(report, "en") == [CFG["strings"]["abnormalNotRetained"]["en"]]
    assert ('<tr class="flag"><td>AS grade (released grade cuts) · <span lang="fr">Grade de sténose aortique (seuils publiés)</span></td>'
            '<td class="num wrap">Severe · <span lang="fr">Sévère</span></td></tr>') in CustomPredictionService.render_html(predictions)


def test_only_the_stenosis_grade_can_be_read():
    report = er.build_report("EchoAlign", {"predictions": {"allHeads": {"aortic_stenosis_grade": ordinal("aortic_stenosis_grade", 3)}}})
    assert er.conclusion_lines(report, "en") == ["Not assessed: this report could not interpret any result"] and not er.assessed(report)


def test_percentages_stay_between_0_and_100():
    chances = {"normal": 0.0, "trace": 0.0, "mild": 0.0, "moderate": 0.51, "severe": 0.51}
    head = {"type": "ordinal", "probabilities": chances, "expectedGrade": 3.57, "grade": "severe", "gradeIndex": 4}
    report = er.build_report("EchoAlign", {"predictions": {"allHeads": every_head(aortic_regurgitation_grade=head)}})
    assert "102 %" not in json.dumps(report) and er.conclusion_lines(report, "en") == [NOT_READ]
    rounded = dict(chances, moderate=0.0001, severe=1.0)  # what rounding to 4 decimals can give
    head = {"type": "ordinal", "probabilities": rounded, "expectedGrade": 4.0, "grade": "severe", "gradeIndex": 4}
    line = er.conclusion_lines(er.build_report("EchoAlign", {"predictions": {"allHeads": every_head(aortic_regurgitation_grade=head)}}))[0]
    assert "P(moderate or severe) 100 %" in line


@pytest.mark.parametrize("change", [
    lambda s: s["ai"][0].update(probability=1.5, threshold=-0.2), lambda s: s["ai"][0].update(display="x"), lambda s: s["ai"][0].update(flagged=True),
    lambda s: s["notes"].append({"en": "x", "fr": "x"}), lambda s: s["title"].update(en="x")], ids=["percent", "text", "flag", "note", "title"])
@pytest.mark.parametrize("version", [lambda stored: stored, as_0_1_12], ids=["0.1.14", "0.1.12"])
def test_a_section_that_differs_from_the_outputs_is_refused(change, version):
    stored = version(answer())
    change(stored["structuredReport"]["sections"][0])
    assert page({"result": stored}) == "refused"


@pytest.mark.parametrize("change", [{"pSevere": 1.5}, {"pAny": -0.2}, {"grade": "severe"}, {"moderateOrSevereCalled": True}, {"moderateOrSevereCalled": None}])
@pytest.mark.parametrize("version", [lambda stored: stored, as_0_1_12], ids=["0.1.14", "0.1.12"])
def test_a_screening_that_differs_from_the_outputs_is_refused(change, version):
    stored = version(answer())
    next(s for s in stored["structuredReport"]["sections"] if s["id"] == "av")["asScreening"].update(change)
    assert page({"result": stored}) == "refused"


@pytest.mark.parametrize("change", [
    dict(incompleteText={"en": "Incomplete report: x", "fr": "Rapport incomplet : x"}),
    dict(noAbnormality=False, incompleteText={"en": "Incomplete report: x", "fr": "x"},
         noAbnormalityText={"en": "No significant abnormality detected (AI only).", "fr": "Aucune anomalie significative détectée (IA seule)."}),
    dict(aiSkipped={"code": "STUDY_TOO_LARGE", "reason": {"en": "x", "fr": "x"}}), dict(conclusion=[{"line": {"en": "x", "fr": "x"}}]),
    dict(conclusionSources={"measured": True, "ai": True}), dict(noAbnormality=False), dict(hasMeasured=True), dict(thresholdsVersion="2026-12-22.1"),
    dict(noAbnormalityText={"en": "No significant  abnormality detected (AI only)", "fr": "x"})], ids=lambda change: " ".join(change))
def test_a_stored_report_that_differs_from_its_result_is_refused(change):
    stored = answer()
    stored["structuredReport"].update(change)
    assert page({"result": stored}) == "refused"


def test_measured_values_that_contributed_are_there():
    stored = answer(measured_values())
    stored["structuredReport"]["hasMeasured"] = False
    assert page({"result": stored}) == "refused"


def test_a_part_of_the_outputs_is_not_a_normal_exam_of_0_1_10():
    head = {"ejection_fraction": regression("ejection_fraction", 61.0)}
    drawn = page({"result": {"predictions": {"summary": {}, "keyHeads": head, "allHeads": head}}})
    assert not reassuring(drawn) and NOT_READ in drawn


@pytest.mark.parametrize("measured", [{"ava": 0.7}, None], ids=["valve area", "age"])
def test_a_study_that_was_not_run_is_normal_only_with_a_graded_value(measured):
    from logic import skip_result
    from report_mutations import sr_result
    entry = ({"site": "Aortic Valve", "measurement": "Aortic Valve Area", "value": 0.7, "unit": "cm2"} if measured
             else {"site": "Patient", "measurement": "Subject Age", "value": 70.0, "unit": ""})
    predictions = skip_result("TEE_NOT_SUPPORTED", "transesophageal echo (TEE) is not supported")
    for report in ({}, {"structuredReport": {"schema": er.SCHEMA, "conclusion": []}}):
        drawn = page({"result": {"predictions": predictions, "diagnosis": predictions["skipMessage"], **report}, "measured": sr_result([entry])})
        assert not reassuring(drawn) and "Not assessed: the AI model did not run" in drawn


@pytest.mark.parametrize("change", [{"skipReason": "OTHER"}, {"skipReason": 7}, {"clipsUsed": 3}, {"allHeads": every_head()}, {"summary": {"ejectionFraction": 60}},
                                    {"skipReason": None}], ids=lambda change: " ".join(change))
def test_a_study_that_was_skipped_and_has_a_result_is_not_read(change):
    from logic import skip_result
    predictions = {**skip_result("TEE_NOT_SUPPORTED", "transesophageal echo (TEE) is not supported"), **change}
    report = er.build_report("EchoAlign", {"predictions": predictions}, measured_values())
    assert er.conclusion_lines(report, "en") == [NOT_READ] and report["conclusionSources"] == {"measured": True, "ai": False}


SKIPS = [("TEE_NOT_SUPPORTED", "transesophageal echo (TEE) is not supported", "transesophageal echo is not supported"),
         ("NO_VIDEO_CLIPS", "no usable transthoracic echo clips in the study", "no usable video clips"),
         ("STUDY_TOO_LARGE", "more than 200 usable clips (limit of this research model)", "study too large for this model")]


@pytest.mark.parametrize("code,message,why", SKIPS, ids=[code for code, _m, _w in SKIPS])
@pytest.mark.parametrize("prefix", ["[Research use only] ", ""], ids=["0.1.5-0.1.7", "0.1.8 and later"])
def test_a_skipped_study_of_every_earlier_version_says_why_the_model_did_not_run(code, message, why, prefix):
    """0.1.5 to 0.1.7 wrote a prefix before the message in ``diagnosis``."""
    from logic import skip_result
    predictions = {"researchUseOnly": True, "banner": "Research use only", **skip_result(code, message)}
    result = {"predictions": predictions, "diagnosis": prefix + predictions["skipMessage"]}
    assert f"Not assessed: the AI model did not run ({why}) and the study has no measured values" in page({"result": result})
    for said in (prefix + "Not run", prefix + "x", "[Research use only] " + result["diagnosis"] + " "):
        drawn = page({"result": {**result, "diagnosis": said}})
        assert "did not run (" not in drawn and not reassuring(drawn)


def test_the_page_draws_no_text_of_a_skipped_result():
    from logic import skip_result
    predictions = {**skip_result("TEE_NOT_SUPPORTED", "x"), "skipMessage": "No significant abnormality detected"}
    assert not reassuring(CustomPredictionService.render_html(predictions))


def test_findings_of_an_earlier_report_that_the_redrawn_page_cannot_show_are_not_lost_in_silence():
    """0.1.6 to 0.1.10 with an SR in the study: the page is built again without its values, which api-pacs does not send."""
    stored = without_report(answer())
    stored["structuredReport"] = {"schema": er.SCHEMA, "conclusion": [{"source": "measured", "line": {"en": "Severe aortic stenosis", "fr": "x"}}]}
    drawn = page({"result": stored})
    assert not reassuring(drawn) and "the measured values of the study were not read" in drawn
    stored["structuredReport"]["conclusion"] = []
    assert not reassuring(page({"result": stored}))  # every release stored its sections: without them nothing is known of its rows
    stored["structuredReport"]["sections"] = []
    assert "No significant abnormality detected (measured + AI)" in page({"result": stored})


def test_values_that_were_not_read_are_not_read_twice(monkeypatch):
    calls = []
    monkeypatch.setattr(er, "build_report", lambda *args, **kwargs: calls.append(args) or 1 / 0)
    assert CustomPredictionService.structured_report(stored_predictions(), er.MEASURED_NOT_READ) is None and len(calls) == 1
    assert CustomPredictionService.structured_report(stored_predictions(), measured_values()) is None and len(calls) == 3


def test_the_thresholds_file_has_the_cuts_of_the_released_heads():
    specs = er._head_specs(CFG)
    assert {key: specs[key]["cuts"] for key in CUTS} == CUTS and all(round(specs[key]["threshold"], 4) == released(key) for key in specs if key not in GRADES and key not in UNITS)
    path = main.Path("/app/models/echoalign_private_heads.json") if hasattr(main, "Path") else __import__("pathlib").Path("/app/models/echoalign_private_heads.json")
    if not path.exists():
        pytest.skip("the released heads are in the image only")
    heads = json.loads(path.read_text())
    for key, spec in specs.items():
        assert spec.get("cuts") == heads[key].get("cuts") and spec.get("threshold") == heads[key].get("threshold") and "boundary_thresholds" not in heads[key]


# --------------------------------------------------------------- outputs that are no measurement


NO_ESTIMATE = {"en": "this output stays in a narrow range across exams; do not read it as a measurement",
               "fr": "cette sortie reste dans un intervalle étroit d'un examen à l'autre ; ne pas la lire comme une mesure"}


def no_estimate_part(report, key):
    """(where the output is drawn, its value, error band and note), taken out of the report."""
    if key == "transaortic_peak_velocity":
        screening = next(section["asScreening"] for section in report["sections"] if section["id"] == "av")
        return screening.pop("vmax"), screening.pop("vmaxBand"), screening.pop("vmaxDetail")
    section, row = next((section, row) for section in report["sections"] for row in section["ai"] if row["key"] == key)
    section["ai"].remove(row)
    assert row["flagged"] is False
    return row["value"], row["band"], row["detail"]


@pytest.mark.parametrize("key,value,low", [
    ("rvsp", 20.0, 30.0), ("rvsp", 45.9, 30.0), ("rvsp", 50.6, 30.0), ("rvsp", 80.0, 30.0), ("pa_pressure", 45.9, 30.0), ("pa_pressure", 46.0, 30.0), ("pa_pressure", 80.0, 30.0),
    ("transaortic_peak_velocity", 1.1, 1.2), ("transaortic_peak_velocity", 2.76, 1.2), ("transaortic_peak_velocity", 5.1, 1.2), ("aortic_root_dimension", 4.09, 3.0), ("aortic_root_dimension", 5.6, 3.0)])
@pytest.mark.parametrize("measured", [None, {}, {"tr": 60.0}])
def test_an_output_in_a_narrow_range_is_no_measurement(key, value, low, measured):
    """Its row says so. It is never highlighted, has no error band, and nothing else of the report depends on it."""
    measured = None if measured is None else measured_values(**measured)
    heads = every_head(**{key: regression(key, value)})
    report, other = report_of(heads, measured), report_of(every_head(**{key: regression(key, low)}), measured)
    assert no_estimate_part(report, key) == (value, None, NO_ESTIMATE) and no_estimate_part(other, key)[0] == low
    assert report == other
    stored = answer(measured, heads)
    drawn = page({"result": stored})
    assert NO_ESTIMATE["en"] in drawn and __import__("html").escape(NO_ESTIMATE["fr"]) in drawn
    assert not any(band in drawn for band in ("± 26.5", "± 1.14", "± 0.57"))
    assert reassuring(drawn) is (not measured or measured == measured_values())


def test_a_stored_report_without_its_note_is_refused():
    stored = answer(heads=every_head(pa_pressure=regression("pa_pressure", 56.7)))
    for section in stored["structuredReport"]["sections"]:
        for row in section["ai"]:
            row.pop("detail", None)
    assert page({"result": stored}) == "refused"


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1"])
def test_a_high_pressure_in_an_earlier_result_is_drawn_as_it_was(version):
    """0.1.10 (no report), 0.1.11 and 0.1.12: the row without a note."""
    for measured in (None, measured_values()):
        stored = answer(measured, every_head(rvsp=regression("rvsp", 56.7), pa_pressure=regression("pa_pressure", 56.7)))
        stored = as_earlier(stored, version)
        drawn = page({"result": stored})
        assert reassuring(drawn) and "46 mmHg" not in drawn and '<tr class="flag">' not in drawn
        drawn = page({"result": without_report(stored), **({"measured": measured} if measured else {})})
        assert reassuring(drawn) and "46 mmHg" not in drawn and '<tr class="flag">' not in drawn


# ------------------------------------------------------------- the third review


SEVERE = {"lv_systolic_dysfunction_grade": ordinal("lv_systolic_dysfunction_grade", 3), "ejection_fraction": regression("ejection_fraction", 25.0)}


def claims_measured_support(stored, texts):
    """The report says that normal measured values overrule the AI results, in the words of a real one."""
    report = stored["structuredReport"]
    report.update(conclusion=[], hasMeasured=True, conclusionSources={"measured": True, "ai": True}, noAbnormality=True, noAbnormalityText=CFG["strings"]["noAbnormality"])
    for section in report["sections"]:
        section["notes"] = texts.get(section["id"], [])
    return stored


def as_version(stored, version):
    """An earlier version also said "no abnormality" beside an AI result that the measured values overrule."""
    if version == CFG["version"]:
        return stored
    stored = as_earlier(stored, version)
    if not stored["structuredReport"]["conclusion"]:
        stored["structuredReport"].update(noAbnormality=True, noAbnormalityText=CFG["strings"]["noAbnormality"])
    return stored


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1", CFG["version"]])
def test_measured_values_in_the_prose_of_a_stored_report_are_no_measured_values(version):
    """The finding of the review: a note with 'LVEF 61 %' and no measured row at all."""
    real = as_version(answer(measured_values(lvef=61.0), every_head(**SEVERE)), version)
    assert page({"result": real}) != "refused"
    notes = {section["id"]: section["notes"] for section in real["structuredReport"]["sections"]}
    assert "LVEF 61 %" in json.dumps(notes)
    stored = claims_measured_support(as_version(answer(heads=every_head(**SEVERE)), version), notes)
    if version == CFG["version"]:
        stored["structuredReport"].update(noAbnormality=False, noAbnormalityText=CFG["strings"]["abnormalNotRetained"])
    assert not any(section["measured"] for section in stored["structuredReport"]["sections"])
    drawn = page({"result": stored})
    if version == CFG["version"]:
        assert drawn == "refused"
    else:  # as if the LVEF had no site: the finding of the AI is back, and the number of the note is nowhere
        assert NOT_VERIFIABLE["en"] in drawn and "LVEF 61" not in drawn and "FEVG 61" not in drawn
        assert not reassuring(drawn) and "reduced LV systolic function" in drawn


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1", CFG["version"]])
@pytest.mark.parametrize("value", [25.0, 0.0, -25.0])
def test_a_computed_index_without_its_volume_is_refused(version, value):
    stored = as_version(answer(measured_values()), version)
    assert page({"result": stored}) != "refused"
    atria = next(section for section in stored["structuredReport"]["sections"] if section["id"] == "atria")
    index = next(row for row in atria["measured"] if row.get("derived"))
    if value == 25.0:
        atria["measured"] = [row for row in atria["measured"] if "Left Atrium Systolic Volume" != row.get("measurement")]
    else:
        index.update(value=value, display=f"{value:.0f} mL/m²")
    assert page({"result": stored}) == "refused"


def sr_with(changes):
    """The normal SR with some entries changed: {position: changes}."""
    entries = copy.deepcopy(measured_values()["measurements"])
    for index, change in changes.items():
        entries[index].update(change)
    return sr_result(entries)


BY_CODE = {3: {"measurement": "LV EF"}, 4: {"measurement": "E/e' avg"}, 9: {"measurement": "TR max PG"}, 10: {"measurement": "AV Vmax"},
           11: {"measurement": "AV mean PG"}, 12: {"measurement": "AVA"}}
REAL_SRS = {"by code": BY_CODE, "one by code": {3: {"measurement": "LV EF"}}, "Regurgitant": {9: {"flowDirection": "Regurgitant"}},
            "Regurgitant, no mode": {9: {"flowDirection": "Regurgitant", "mode": None}}, "both": {**BY_CODE, 9: {"measurement": "TR max PG", "flowDirection": "Regurgitant"}},
            "Antegrade": {10: {"flowDirection": "Antegrade"}}}


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1", CFG["version"]])
@pytest.mark.parametrize("heads", [{}, SEVERE], ids=["normal", "severe"])
@pytest.mark.parametrize("name", sorted(REAL_SRS))
def test_a_real_stored_report_is_drawn_whatever_the_names_of_its_measurements(name, heads, version):
    """The measurements are found by their code, and the words of the flow direction are those of the device."""
    measured = sr_with(REAL_SRS[name])
    assert set(measured["summary"]) == set(measured_values()["summary"])
    drawn = page({"result": as_version(answer(measured, every_head(**heads)), version)})
    assert drawn != "refused" and (reassuring(drawn) is (not heads or version != CFG["version"]))


@pytest.mark.parametrize("changed", [{"lvef": 32.0}, {"vmax": 4.6, "mg": 55.0, "ava": 0.7}, {"tr": 60.0}, {"ava": 0.8}, {"tr": 60.0, "flow": "Regurgitant"}])
def test_abnormal_measurements_found_by_code_are_drawn_too(changed):
    entries = copy.deepcopy(measured_values(**{k: v for k, v in changed.items() if k != "flow"})["measurements"])
    if "flow" in changed:
        entries[9].update(flowDirection=changed["flow"], mode=None)
    for index, change in BY_CODE.items():
        entries[index].update(change)
    for version in ("2026-12-24.1", "2026-12-25.1", CFG["version"]):
        drawn = page({"result": as_version(answer(sr_result(entries)), version)})
        assert drawn != "refused" and not reassuring(drawn)


def test_an_ejection_fraction_without_a_site_has_its_row():
    measured = sr_with({3: {"site": "Unspecified"}})
    stored = answer(measured)
    rows = [row for section in stored["structuredReport"]["sections"] if section["id"] == "lv" for row in section["measured"]]
    assert any(row["measurement"] == "Left Ventricular Ejection Fraction" and row["value"] == 62.0 for row in rows)
    assert reassuring(page({"result": stored}))
    # Up to 0.1.12 it had none: the report claims a value that it does not show.
    for section in stored["structuredReport"]["sections"]:
        section["measured"] = [row for row in section["measured"] if row.get("measurement") != "Left Ventricular Ejection Fraction"]
    claims = claims_measured_support(as_version(answer(measured, every_head(**SEVERE)), "2026-12-25.1"), {})
    assert page({"result": claims}) == "refused"


NOT_VERIFIABLE = {"en": "measured values not verifiable in this stored report", "fr": "valeurs mesurées non vérifiables dans ce rapport enregistré"}
LAVI = {"site": "Unspecified", "measurement": "Left Atrial End Systolic Volume Index", "code": "00000-0", "unit": "ml/m2", "samples": 1, "rule": "mean"}


def without_rows(version, heads=None, lvef=None, lavi=None, method=None, others=True):
    """A real report of 0.1.11 or 0.1.12 whose LVEF or LAVI has no site: it was graded and had no row."""
    entries = copy.deepcopy(measured_values(**({"lvef": lvef} if lvef else {}))["measurements"])
    if lvef:
        entries[3].update(site="Unspecified", **({"method": method} if method else {}))
    if lavi:
        entries = [e for e in entries if e["measurement"] != "Left Atrium Systolic Volume"] + [{**LAVI, "value": lavi}]
    if not others:
        entries = [e for e in entries if e["site"] == "Unspecified"]
    stored = as_version(answer(sr_result(entries), every_head(**(heads or {}))), version)
    names = [name for name, value in (("Left Ventricular Ejection Fraction", lvef), (LAVI["measurement"], lavi)) if value]
    for section in stored["structuredReport"]["sections"]:
        section["measured"] = [row for row in section["measured"] if row.get("measurement") not in names]
    return stored


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1"])
@pytest.mark.parametrize("heads", [{}, SEVERE, {"la_enlargement_grade": ordinal("la_enlargement_grade", 3)}], ids=["normal", "severe", "atrium"])
@pytest.mark.parametrize("others", [True, False])
@pytest.mark.parametrize("values", [{"lvef": 62.0}, {"lvef": 32.0}, {"lvef": 32.0, "method": "Biplane"}, {"lavi": 20.0}, {"lavi": 52.0}, {"lvef": 32.0, "lavi": 52.0}])
def test_an_earlier_report_that_rests_on_a_value_without_a_row_is_drawn_without_it(version, heads, others, values):
    stored = without_rows(version, heads, others=others, **values)
    drawn = page({"result": stored})
    assert drawn != "refused"
    lost = [item["line"]["en"] for item in stored["structuredReport"]["conclusion"] if item["source"] == "measured"]
    if NOT_VERIFIABLE["en"] not in drawn:
        # The page as it was: nothing in it depends on the value.
        assert values in ({"lvef": 62.0}, {"lavi": 20.0}) and others and not lost
        return
    assert NOT_VERIFIABLE["fr"] in drawn and not reassuring(drawn)
    for name in [name for key, names in (("lvef", ("LVEF", "FEVG")), ("lavi", ("LAVI", "VOGi"))) if key in values for name in names]:
        assert f"{name} {values['lvef' if name in ('LVEF', 'FEVG') else 'lavi']:.0f}" not in drawn
    for name, value, limit in (("LVEF", values.get("lvef", 62.0), 50), ("LAVI", -values.get("lavi", 20.0), -34)):
        assert (f"{name} (abnormal value in the stored report)" in drawn) is (value < limit)
    if heads:
        assert ("reduced LV systolic function" if heads is SEVERE else "enlargement") in drawn


def test_an_earlier_report_with_another_difference_too_is_refused():
    def changed(change):
        stored = without_rows("2026-12-25.1", SEVERE, lvef=62.0)
        assert NOT_VERIFIABLE["en"] in page({"result": stored})
        change(stored["structuredReport"])
        return page({"result": stored})

    av = lambda report: next(section for section in report["sections"] if section["id"] == "av")
    assert changed(lambda report: av(report)["measured"].pop(0)) == "refused"
    assert changed(lambda report: av(report)["ai"].pop(0)) == "refused"
    assert changed(lambda report: av(report)["notes"].append({"en": "LVEF 61 %", "fr": "FEVG 61 %"})) == "refused"
    assert changed(lambda report: report.update(noAbnormality=not report["noAbnormality"])) == "refused"
    assert changed(lambda report: report.update(thresholdsVersion=CFG["version"])) == "refused"


@pytest.mark.parametrize("key", sorted(UNITS))
def test_an_ai_number_that_cannot_be_true_is_not_read(key):
    for value in (-20.0, 0.0, 1e5):
        report = report_of(every_head(**{key: regression(key, value)}))
        assert report["noAbnormality"] is False and "impossible value" in report["incompleteText"]["en"], value
        stored = answer(heads=every_head(**{key: regression(key, value)}))
        assert "impossible value" in page({"result": stored})


def test_a_report_with_an_impossible_measured_value_is_drawn_as_it_was_stored():
    stored = answer(measured_values(vmax=-4.6, mg=-55.0))
    drawn = page({"result": stored})
    assert not reassuring(drawn) and "impossible value left out: AV Vmax -4.6 m/s" in drawn
    for change in ({"value": 1.3}, {"quantity": "x"}, {"name": {"en": "x", "fr": "x"}}):
        changed = copy.deepcopy(stored)
        changed["structuredReport"]["impossibleValues"][0].update(change)
        assert page({"result": changed}) == "refused"


def test_a_prediction_page_that_cannot_be_drawn_says_not_assessed(monkeypatch):
    import asyncio
    import base64
    service = CustomPredictionService.__new__(CustomPredictionService)
    monkeypatch.setattr(service, "_guarded_inference", lambda request: stored_predictions(), raising=False)
    monkeypatch.setattr(CustomPredictionService, "render_html", staticmethod(lambda *args, **kwargs: 1 / 0))
    drawn = base64.b64decode(asyncio.run(service._handle_html_output(None))["htmlBase64"]).decode()
    assert er.NOT_ASSESSED["en"] in drawn and not reassuring(drawn)


# One abnormal output of the model, and the measurement that would overrule it.
OVERRULED = {"lv_enlargement_grade": 3, "lvh_grade": 4, "lv_systolic_dysfunction_grade": 3, "ejection_fraction": 25.0, "lv_diastolic_dysfunction_grade": 3,
             "rv_systolic_dysfunction": True, "la_enlargement_grade": 3, "elevated_ra_pressure": True, "aortic_stenosis_classification": True,
             "pulmonary_hypertension_grade": 4, "ascending_aorta_dilation": True, "aortic_stenosis_grade": 3}


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1", CFG["version"]])
def test_property_a_stored_report_that_claims_measurements_it_does_not_show(version):
    """An abnormal result without an SR. Its report takes any part of the report of the same result with a normal SR: the
    notes, the conclusion, the sentence, the sources. Without the measured rows nothing of it is drawn as reassurance, and
    with only a part of the rows neither."""
    problems, count = [], 0
    for key, level in OVERRULED.items():
        if version != CFG["version"] and key == "aortic_stenosis_grade":
            continue  # highlighted today only: ``as_version`` cannot make their earlier report
        heads = every_head(**{key: ordinal(key, level) if key in GRADES else regression(key, level) if key in UNITS else classification(key, True)})
        alone, both = (as_version(answer(sr, heads), version) for sr in (None, measured_values()))
        assert page({"result": both}) != "refused"
        claims = both["structuredReport"]
        fields = [name for name in claims if name != "sections" and claims[name] != alone["structuredReport"].get(name)]
        some = [set(part) for size in (0, 1, len(fields) - 1, len(fields)) for part in itertools.combinations(fields, size)]
        for chosen in some:
            for parts in ((), ("notes",), ("measuredGrade",), ("notes", "measuredGrade"), ("notes", "measuredGrade", "computed")):
                stored = copy.deepcopy(alone)
                report = stored["structuredReport"]
                report.update({name: claims[name] for name in chosen})
                for section in report["sections"]:
                    other = next(s for s in claims["sections"] if s["id"] == section["id"])
                    section.update({name: other[name] for name in parts if name in other})
                    if "computed" in parts:
                        section["measured"] = [row for row in other["measured"] if row.get("derived")]
                count += 1
                if stored != alone and reassuring(page({"result": stored})):
                    problems.append((key, chosen, parts))
    check(problems, count, f"claimed measurements, {version}")


def test_property_damaged_measurements_with_the_names_of_a_device():
    """As test_property_damaged_measurements, for measurements that are found by their code."""
    entries, abnormal = (copy.deepcopy(measured_values(**v)["measurements"]) for v in ({}, ABNORMAL))
    for index, change in {**BY_CODE, 9: {"measurement": "TR max PG", "flowDirection": "Regurgitant"}}.items():
        entries[index].update(change)
        abnormal[index].update(change)
    base, twin = sr_result(entries), sr_result(abnormal)
    names = {BY_CODE[i]["measurement"]: entry["measurement"] for i, entry in enumerate(measured_values()["measurements"]) if i in BY_CODE}

    def allowed(value):
        """Each number is still the one of the undamaged SR, or in the range of the measurement that it is."""
        try:
            return still_the_normal_sr({**sr_result([{**e, "measurement": names.get(e["measurement"], e["measurement"])} for e in value["measurements"]])}) and (
                value["summary"] == sr_result(value["measurements"])["summary"])
        except (KeyError, TypeError, ValueError, AttributeError, OverflowError):
            return False

    numbers = [(path, old) for path, old in __import__("report_mutations").paths(base) if isinstance(old, (int, float)) and path[-1] == "value"]
    cases = [([(path, other)], damaged(base, (path, other))) for path, _old in numbers for other in (-1e4, -4.6, -0.5, 0, 1e-3, 1e4, 1e7, at(twin, path))]
    assert reassuring(page({"result": without_report(answer()), "measured": base}))
    run("measurements found by code", cases, lambda value: page({"result": without_report(answer()), "measured": value}), allowed)
    for changes, value in cases:  # in the report of today and drawn again
        report = CustomPredictionService.structured_report(stored_predictions(), value)
        assert report is None or not report["noAbnormality"] or allowed(value), changes


def test_the_ranges_of_the_model_are_the_ones_of_the_tests():
    assert CFG["plausibleRanges"]["ai"]["EchoAlign"] == QUANTITIES


# ---------------------------------------------------- the fourth review


def refused_within(stored, seconds=20, mebibytes=100):
    """Refused in a bounded time and memory (``mebibytes`` None: time alone, which is not measured well with the other). A step that is not bounded is stopped at the limit and fails the test."""
    def late(*_args):
        raise AssertionError("too slow")

    class Limit(threading.Thread):
        peak, stop = 0, False

        def run(self):
            while not self.stop and tracemalloc.is_tracing():
                self.peak = max(self.peak, tracemalloc.get_traced_memory()[1])
                if self.peak > mebibytes * 2**20:
                    signal.pthread_kill(threading.main_thread().ident, signal.SIGALRM)
                    return
                time.sleep(0.02)

    before = signal.signal(signal.SIGALRM, late)
    if mebibytes:
        tracemalloc.start()
    watch = Limit(daemon=True)
    try:
        signal.alarm(seconds)
        watch.start()
        with pytest.raises(ValueError):
            main.stored_report.rebuilt(stored, stored["structuredReport"])
        assert not mebibytes or tracemalloc.get_traced_memory()[1] < mebibytes * 2**20
    finally:
        signal.alarm(0)
        watch.stop = True
        watch.join()
        tracemalloc.stop()
        signal.signal(signal.SIGALRM, before)
    assert page({"result": stored}) == "refused"


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1", CFG["version"]])
@pytest.mark.parametrize("count", [20, 20000])
def test_a_report_with_too_many_values_in_its_notes_is_refused_in_a_bounded_time(version, count):
    stored = as_version(answer(measured_values()), version)
    note = " ".join(f"LVEF {1 + i / 10**5:.5f} % LAVI {1 + i / 10**5:.5f} mL/m²" for i in range(count))
    stored["structuredReport"]["sections"][0]["notes"].append({"en": note, "fr": "x"})
    refused_within(stored)


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1", CFG["version"]])
@pytest.mark.parametrize("damage", ["rows", "most rows", "label"])
def test_a_report_with_too_many_rows_is_refused_in_a_bounded_time(version, damage):
    """Also with every code under another name, which gives the most ways to read the rows."""
    stored = as_version(answer(sr_with(BY_CODE)), version)
    rows = next(section for section in stored["structuredReport"]["sections"] if section["id"] == "lv")["measured"]
    if damage == "label":
        rows[0]["label"] += " (" + ", ".join("a" * 2 for _ in range(200000)) + ")"
    else:
        rows += [dict(rows[0]) for _ in range(20000 if damage == "rows" else 900)]
        stored["structuredReport"]["noAbnormality"] = False
    refused_within(stored, seconds=30, mebibytes=None if damage == "most rows" else 100)


def test_a_row_of_an_earlier_report_in_another_unit():
    """A row that is only shown is drawn as it was, unless no patient can have it; one that the report grades, in another unit, is refused."""
    entry = {"site": "Left Ventricle", "measurement": "Other", "code": "00000-0", "value": 7.0, "unit": "cm", "samples": 1, "rule": "mean"}
    for version in ("2026-12-24.1", "2026-12-25.1"):
        for unit, value, drawn in (("stone", 7.0, True), ("", 7.0, True), ("ml/s", 7.0, True), ("g", -999999.0, True)):
            stored = as_version(answer(sr_result([*measured_values()["measurements"], entry])), version)
            row = next(row for section in stored["structuredReport"]["sections"] for row in section["measured"] if row.get("measurement") == "Other")
            row.update(unit=unit, value=value, display=er.format_value(value, unit, er._digits_for(unit)))
            assert (page({"result": stored}) != "refused") is drawn, (unit, value)
            assert reassuring(page({"result": stored})) is (value > 0), (unit, value)
        stored = as_version(answer(measured_values()), version)
        row = next(row for section in stored["structuredReport"]["sections"] for row in section["measured"] if row.get("measurement") == "Peak Velocity")
        row.update(unit="cm/s", value=460.0, display="460.0 cm/s")
        assert page({"result": stored}) == "refused"


def test_a_request_that_is_larger_than_a_stored_result_is_not_read():
    class Request:
        async def stream(self):
            for _ in range(5):
                yield b" " * 2**20

    answer_ = asyncio.run(main.render_report(Request()))
    assert main.RENDER_REPORT_MAX_BYTES == 4 * 2**20 and answer_.status_code == 413


# ---------------------------------------------------- the sign of a measurement that is only shown

WRONG_SIGN = [
    ("Left Ventricle", "Left Ventricle Internal Systolic Dimension", -50.0, "cm", {}),
    ("Left Ventricle", "Left Ventricle Internal Systolic Dimension", 0.0, "cm", {}),
    ("Left Ventricle", "Left Ventricular End Systolic Volume", -30.0, "ml", {}),
    ("Left Ventricle", "Left Ventricular End Systolic Volume", 0, "ml", {}),
    ("Left Ventricle", "Left Ventricle Mass", -120.0, "g", {}),
    ("Right Atrium", "Right Atrium Systolic Volume", -0.01, "ml", {}),
    ("Pulmonary Artery", "Main Pulmonary Artery Diameter", 0.0, "cm", {}),
    ("Pericardium", "Other", -1.0, "mmHg", {}),
    ("Left Ventricle", "Heart Rate", 0.0, "1/min", {}),
    ("Left Ventricle", "Left Ventricular Outflow Tract Diameter", 0.0, "cm", {}),
    ("Left Ventricle", "Isovolumic Relaxation Time", -80.0, "ms", {}),
    ("Left Ventricle", "Left Ventricle Internal Systolic Dimension", -5.0, "furlong", {}),
    # A time, a ratio or a size is never negative, whatever else its name says.
    ("Mitral Valve", "Deceleration Time", -180.0, "ms", {}),
    ("Pulmonic Valve", "Acceleration Time", -120.0, "ms", {}),
    ("Left Ventricle", "Time to Peak Longitudinal Strain", -80.0, "ms", {}),
    ("Aortic Valve", "LVOT/AV Velocity Ratio", -0.6, "", {}),
    ("Mitral Valve", "Mitral Valve Area by VTI", -2.0, "cm2", {}),
    ("Left Ventricle", "Left Ventricular Stroke Volume (VTI)", -70.0, "ml", {}),
    # Never 0 in a living patient.
    ("Left Ventricle", "Cardiac Output", 0.0, "l/min", {}),
    ("Left Ventricle", "Cardiac Output", -4.0, "l/min", {}),
    ("Left Ventricle", "Cardiac Index", 0.0, "(l/min)/m2", {}),
    ("Left Ventricle", "Stroke Index", 0.0, "ml/m2", {}),
    ("Left Ventricle", "Ejection Time", 0.0, "ms", {}),
    ("Mitral Valve", "Deceleration Time", 0.0, "ms", {}),
    ("Left Ventricle", "LVIDs", 0.0, "cm", {}),
    ("Left Ventricle", "LVESV", 0.0, "ml", {}),
    ("Left Ventricle", "HR", 0.0, "1/min", {}),
    # Shown as 0.
    ("Left Ventricle", "Heart Rate", 0.4, "1/min", {}),
    ("Left Ventricle", "Left Ventricular End Systolic Volume", 0.4, "ml", {}),
    ("Left Ventricle", "Left Ventricle Internal Systolic Dimension", 0.004, "cm", {}),
    # The names of a device, of TID 5200 and of a language: the code or the unit says what it is.
    ("Left Ventricle", "E Velocity to Lateral Annulus E Velocity", -8.0, "", {}),
    ("Mitral Valve", "Mitral E Velocity to A Velocity", -1.2, "", {}),
    ("Mitral Valve", "E Velocity to A Velocity", 0.0, "", {}),
    ("Right Ventricle", "Right Ventricular Ejection Fraction", 0.0, "%", {}),
    ("Right Ventricle", "RVEF", 0.0, "%", {}),
    ("Left Atrium", "Left Atrial Ejection Fraction", 0.0, "%", {}),
    ("Left Ventricle", "Fractional Shortening", -30.0, "%", {}),
    ("Right Ventricle", "Fractional Area Change", 0.0, "%", {}),
    ("Aortic Valve", "Volume Flow", 0.0, "ml/s", {"flowDirection": "Antegrade Flow", "code": "33878-0"}),
    ("Aortic Valve", "Volume Flow", -90.0, "ml/s", {"code": "33878-0"}),
    ("Left Ventricle", "Isovolumic Relaxation Time", 0.0, "ms", {}),
    ("Left Ventricle", "LVET", 0.0, "ms", {}),
    ("Aortic Valve", "Aortic Regurgitation Pressure Half-Time", 0.0, "ms", {"flowDirection": "Regurgitant Flow"}),
    ("Left Ventricle", "CO", 0.0, "l/min", {}),
    ("Left Ventricle", "LVESVi", 0.0, "ml/m2", {}),
    ("Right Ventricle", "RVIDd", 0.0, "cm", {}),
    ("Left Ventricle", "LVOT Diameter for VTI", -2.0, "cm", {}),
    ("Left Ventricle", "Diametre telesystolique", -4.0, "cm", {"code": "29438-9"}),
    ("Right Ventricle", "Fraction raccourcie VD", 0.0, "%", {"code": "79936-1"}),
    ("Left Ventricle", "Debit", 0.0, "l/min", {}),
    ("Mitral Valve", "MR Volume", -20.0, "ml", {}),
    ("Aorta", "Systolic Blood Pressure", 0.0, "mmHg", {}),
]
# A direction, a deformation or a difference has a sign, and an absent regurgitation, effusion or shunt measures 0.
RIGHT_SIGN = [
    ("Left Ventricle", "Basal Septal Longitudinal Strain", -18.0, "%", {}),
    ("Left Ventricle", "Peak Strain Rate", -1.1, "1/s", {}),
    ("Left Ventricle", "GLS", -18.0, "%", {}),
    ("Pulmonic Valve", "PV Vmax", -0.9, "m/s", {}),
    ("Mitral Valve", "Peak Tissue Velocity", -8.0, "cm/s", {}),
    ("Pulmonic Valve", "Velocity Time Integral", -14.0, "cm", {}),
    ("Mitral Valve", "Deceleration Slope", -3.0, "m/s2", {}),
    ("Left Ventricle", "Septal to Posterior Wall Motion Delay", -20.0, "ms", {}),
    ("Aortic Valve", "Regurgitant Volume", 0.0, "ml", {}),
    ("Mitral Valve", "Effective Orifice Area", 0.0, "cm2", {"flowDirection": "Regurgitant Flow"}),
    ("Pericardium", "Pericardial Effusion Diameter", 0.0, "cm", {}),
    ("Mitral Valve", "Peak Gradient", 0.0, "mmHg", {}),
    # The names of a device.
    ("Left Ventricle", "GLS_Avg", -18.5, "%", {}),
    ("Left Ventricle", "GLPS_A4C", -19.2, "%", {}),
    ("Right Ventricle", "RVFWS", -24.0, "%", {}),
    ("Left Atrium", "LAScd", -15.0, "%", {}),
    ("Left Ventricle", "Global Area Strain", -30.0, "%", {}),
    ("Pulmonic Valve", "PV TVI", -14.0, "cm", {}),
    ("Pulmonic Valve", "PV_Vmax", -0.9, "m/s", {}),
    ("Pulmonic Valve", "PV Vpeak", -0.9, "m/s", {}),
    ("Pulmonic Valve", "Time Averaged Peak Velocity", -0.5, "m/s", {}),
    ("Mitral Valve", "Septal a'", -8.0, "cm/s", {}),
    ("Right Ventricle", "RV e'", -8.0, "cm/s", {}),
    ("Left Ventricle", "IVMD", -25.0, "ms", {}),
    # What is absent or closed: the site says so too.
    ("Inferior Vena Cava", "Diameter", 0.0, "cm", {}),
    ("Inferior Vena Cava", "Inferior Vena Cava Diameter", 0.0, "cm", {}),
    ("Vena Contracta", "Diameter", 0.0, "cm", {}),
    ("Pericardial Effusion", "Thickness", 0.0, "cm", {}),
    ("Atrial Septal Defect", "Diameter", 0.0, "cm", {}),
    ("Mitral Valve", "MR Jet Area", 0.0, "cm2", {}),
    ("Mitral Valve", "MR Volume", 0.0, "ml", {}),
    ("Mitral Valve", "PISA Area", 0.0, "cm2", {}),
    # A difference of two durations, a jet away from the probe, the strain of a device.
    ("Pulmonary Venous Structure", "Pulmonary Vein A-Wave Duration - Mitral Valve A-Wave Duration", -20.0, "ms", {}),
    ("Pulmonary Venous Structure", "Ar-A Duration", -10.0, "ms", {}),
    ("Pulmonary Venous Structure", "PV Ar-A", -10.0, "ms", {}),
    ("Pulmonary Venous Structure", "Ar-A Time", -10.0, "ms", {}),
    ("Mitral Valve", "T(E-e')", -10.0, "ms", {}),
    ("Mitral Valve", "Ecart de duree", -10.0, "ms", {"code": "59114-9"}),
    *(("Mitral Valve", name, -5.2, "m/s", {}) for name in ("MRVmax", "TRVmax", "ARVmax", "PRVmax", "MRVmean", "TRVmean")),
    ("Pulmonic Valve", "Time Mean Velocity", -0.6, "m/s", {}),
    ("Pulmonic Valve", "Time Peak Velocity", -0.6, "m/s", {}),
    *(("Left Ventricle", name, -19.5, "%", {}) for name in ("LVGLS", "RVGLS", "EndoGLS", "EpiGLS", "MyoGLS", "RV FWLS", "RVFWLS", "LAS_cd", "LAS ct")),
    ("Left Ventricle", "GLSR", -1.1, "1/s", {}),
    ("Pulmonic Valve", "ITV", -14.0, "cm", {"code": "20354-7"}),
    ("Pulmonic Valve", "RVOT VTI", -14.0, "cm", {}),
    ("Left Ventricle", "Long Axis Displacement", -1.2, "cm", {}),
    ("Mitral Valve", "dP/dt", -900.0, "mmHg/s", {}),
    ("Mitral Valve", "Doppler Angle", -20.0, "deg", {}),
    ("Right Ventricle", "Volume Change", -5.0, "ml", {}),
    ("Mitral Valve", "Regurgitant Fraction", 0.0, "%", {}),
    ("Mitral Valve", "Volume Flow", 0.0, "ml/s", {"flowDirection": "Regurgitant Flow", "code": "33878-0"}),
    ("Mitral Valve", "EROA", 0.0, "cm2", {}),
    ("Left Ventricle", "LV Ts-SD", 0.0, "ms", {"code": "80048-2"}),
    ("Mitral Valve", "Mean Gradient", 0.3, "mmHg", {}),
    ("Pericardium", "Other", 0.0, "mmHg", {}),
]
# Shown, but neither the code, the name nor the unit says whether it can be so: the exam is not called normal on its account.
UNCERTAIN_SIGN = [
    ("Left Ventricle", "Other", -3.0, "cm", {}),
    ("Left Ventricle", "Other", 0.0, "cm", {}),
    ("Left Ventricle", "Other", -3.0, "%", {}),
    ("Left Ventricle", "Other", 0.0, "%", {}),
    ("Aortic Valve", "Volume Flow", 0.0, "ml/s", {"code": "33878-0"}),
    # Real, and not of a normal exam: a wall that thins, a vein that widens in inspiration.
    ("Left Ventricle", "Interventricular Septum Thickening", -12.0, "%", {}),
    ("Inferior Vena Cava", "Inferior Vena Cava Collapsibility Index", -10.0, "%", {}),
]


def with_measurement_of(site, name, value, unit, more, **changed):
    entry = {"site": site, "measurement": name, "code": "00000-0", **more, "value": value, "unit": unit, "samples": 1, "rule": "mean"}
    return sr_result([*measured_values(**changed)["measurements"], entry])


@pytest.mark.parametrize("site,name,value,unit,more", WRONG_SIGN)
def test_a_negative_value_or_a_size_of_zero_is_left_out_and_named(site, name, value, unit, more):
    report = report_of(every_head(), with_measurement_of(site, name, value, unit, more))
    assert report["noAbnormality"] is False and not reassuring(json.dumps(report, ensure_ascii=False))
    assert [(item["source"], item["quantity"], item["name"], item["value"]) for item in report["impossibleValues"]] == [
        ("measured", None, {"en": name, "fr": name}, value)]
    assert name not in [row["measurement"] for section in report["sections"] for row in section["measured"] if not row.get("derived")]
    said = report["noAbnormalityText"]
    assert said["en"].startswith("Not assessed: ") and f"impossible value left out: {name} {value:.4g}" in said["en"]
    assert said["fr"].startswith("Non évalué : ") and f"valeur impossible écartée : {name} " + f"{value:.4g}".replace(".", ",") in said["fr"]
    # Beside a finding: the finding stays, and the report says that it is incomplete.
    found = report_of(every_head(), with_measurement_of(site, name, value, unit, more, lvef=32.0))
    assert "LVEF 32 %" in json.dumps(found["conclusion"]) and "impossible value left out" in found["incompleteText"]["en"]
    assert "valeur impossible écartée" in found["incompleteText"]["fr"]


@pytest.mark.parametrize("site,name,value,unit,more", RIGHT_SIGN)
def test_a_value_that_can_have_this_sign_is_shown(site, name, value, unit, more):
    report = report_of(every_head(), with_measurement_of(site, name, value, unit, more))
    assert report["noAbnormality"] is True and "impossibleValues" not in report
    assert (name, value) in [(row.get("measurement"), row["value"]) for section in report["sections"] for row in section["measured"]]


@pytest.mark.parametrize("site,name,value,unit,more", WRONG_SIGN)
def test_a_stored_report_with_such_a_value_is_drawn_as_it_was_stored(site, name, value, unit, more):
    stored = answer(with_measurement_of(site, name, value, unit, more, lvef=32.0))
    drawn = page({"result": stored})
    assert f"impossible value left out: {name}" in drawn and "valeur impossible écartée" in drawn and not reassuring(drawn)
    for change in ({"value": 3.0}, {"name": {"en": "Peak Strain", "fr": "Peak Strain"}, "value": -3.0, "unit": "%"}):
        changed = copy.deepcopy(stored)
        item = changed["structuredReport"]["impossibleValues"][0]
        item.update(change)
        if "name" in change:
            item.pop("code", None)  # it says what the value is, whatever the name
        assert page({"result": changed}) == "refused"
        # Refused for the value itself, before its text is compared.
        with pytest.raises(ValueError, match="calls impossible"):
            main.stored_report._impossible(changed["structuredReport"], CFG)


def stored_by(version, site, name, value, unit, label=None):
    """A normal result as a release before 0.1.14 stored it, with a measurement that it showed."""
    normal = as_version(answer(measured_values()), version) if version in ("2026-12-24.1", "2026-12-25.1") else {**answer(measured_values())}
    normal = json.loads(json.dumps(normal))
    normal["structuredReport"]["thresholdsVersion"] = version
    home = er.route_sr_measurement({"site": site, "measurement": name}, CFG)
    rows = next(section for section in normal["structuredReport"]["sections"] if section["id"] == home)["measured"]
    entry = {"site": site, "measurement": name, "value": value, "unit": unit}
    shown = {"label": label or er._measurement_label(entry), **entry, "unit": er._unit_display(unit)}
    at = next((i for i, row in enumerate(rows) if row.get("derived")), len(rows))
    rows.insert(at, {**shown, "display": er.format_value(value, shown["unit"], er._digits_for(shown["unit"]))})
    return normal


BEFORE = ("2026-12-24.1", "2026-12-25.1", "2026-12-25.12")


@pytest.mark.parametrize("version", BEFORE)
@pytest.mark.parametrize("site,name,value,unit", [
    ("Mitral Valve", "Deceleration Time", -180.0, "ms"), ("Aortic Valve", "LVOT/AV Velocity Ratio", -0.6, ""),
    ("Left Ventricle", "Cardiac Output", 0.0, "l/min"), ("Left Ventricle", "Heart Rate", 0.4, "1/min")])
def test_an_earlier_report_that_shows_an_impossible_value_is_drawn_without_it(version, site, name, value, unit):
    """It said "no abnormality" beside the value. Not refused, and never drawn as normal."""
    stored = stored_by(version, site, name, value, unit)
    assert reassures_(stored)
    drawn = page({"result": stored})
    assert drawn != "refused" and not reassuring(drawn)
    if name == "Cardiac Output" and version in BEFORE[:2]:  # the row does not say whether the flow is regurgitant
        assert f"negative or zero value not verified: {name} 0" in drawn and "impossible value" not in drawn
    else:
        assert f"impossible value left out: {name} {value:.4g}" in drawn and drawn.count(name) == 2  # once in each language
    normal = page({"result": stored_by(version, site, name, {"ms": 180.0, "": 0.6, "l/min": 5.0, "1/min": 70.0}[unit], unit)})
    assert reassuring(normal)


@pytest.mark.parametrize("version", BEFORE[:2])
@pytest.mark.parametrize("value", [-50.0, 0.0])
def test_an_earlier_report_that_shows_a_size_that_cannot_be_says_so(version, value):
    drawn = page({"result": stored_by(version, "Left Ventricle", "Left Ventricle Internal Systolic Dimension", value, "cm")})
    said = "impossible value left out" if value else "negative or zero value not verified"
    assert f"{said}: Left Ventricle Internal Systolic Dimension" in drawn and not reassuring(drawn)


@pytest.mark.parametrize("version", BEFORE[:2])
@pytest.mark.parametrize("site,name,value,unit,more", [case for case in RIGHT_SIGN if not case[4]])
def test_an_earlier_report_with_a_value_that_can_be_negative_or_zero_is_drawn_as_it_was(version, site, name, value, unit, more):
    if name == "Inferior Vena Cava Diameter":
        return  # the exam of stored_by has one already
    drawn = page({"result": stored_by(version, site, name, value, unit)})
    label = er._measurement_label({"site": site, "measurement": name, "unit": unit})
    assert reassuring(drawn) and __import__("html").escape(label) in drawn and "impossible value" not in drawn


@pytest.mark.parametrize("version", BEFORE[:2])
def test_an_earlier_regurgitation_of_zero_is_drawn_and_not_called_normal(version):
    """Only its label says that the flow is regurgitant, and a label is not read for that."""
    stored = stored_by(version, "Mitral Valve", "Effective Orifice Area", 0.0, "cm2", "Effective Orifice Area (Flow Convergence, Regurgitant Flow)")
    drawn = page({"result": stored})
    assert not reassuring(drawn) and "Flow Convergence, Regurgitant Flow" in drawn and "negative or zero value not verified: Effective Orifice Area 0" in drawn


@pytest.mark.parametrize("version", BEFORE[:2])
def test_an_earlier_collapsed_vena_cava_is_drawn(version):
    stored = stored_by(version, "Left Ventricle", "Other", 7.0, "cm")
    row = next(row for section in stored["structuredReport"]["sections"] for row in section["measured"] if row["measurement"] == "Inferior Vena Cava Diameter")
    row.update(value=0.0, display="0.00 cm")
    assert reassuring(page({"result": stored}))


STORED_SIGNS = json.loads((__import__("pathlib").Path(__file__).parent / "fixtures/stored_signs_0.1.13.json").read_text(encoding="utf-8"))


@pytest.mark.parametrize("case", STORED_SIGNS, ids=lambda case: case["name"])
def test_a_report_of_0_1_13_that_called_a_right_value_impossible_is_drawn_as_it_was(case):
    """Written by the released code: a collapsed vein, the strain of a device, a unit with a point."""
    assert "impossible value left out" in case["page"]
    assert same_but_for_the_words(page({"result": case["result"]}), case["page"])


def reassures_(stored):
    return stored["structuredReport"]["noAbnormality"] is True

@pytest.mark.parametrize("site,name,value,unit,more", UNCERTAIN_SIGN)
def test_a_value_whose_sign_nothing_explains_is_shown_and_the_exam_is_not_called_normal(site, name, value, unit, more):
    report = report_of(every_head(), with_measurement_of(site, name, value, unit, more))
    assert (name, value) in [(row.get("measurement"), row["value"]) for section in report["sections"] for row in section["measured"]]
    assert report["noAbnormality"] is False and "impossibleValues" not in report and not er.reassures(report)
    assert report["uncertainValues"] == [er.impossible_value("measured", None, value, unit, CFG, name, {"site": site, "code": "00000-0", **more})]
    shown = f"{name} {value:.4g} {er._unit_display(unit)}"
    assert report["noAbnormalityText"]["en"] == f"Not assessed: negative or zero value not verified: {shown}"
    assert report["noAbnormalityText"]["fr"] == f"Non évalué : valeur négative ou nulle non vérifiée : {shown}"
    positive = report_of(every_head(), with_measurement_of(site, name, 3.0, unit, more))
    assert positive["noAbnormality"] is True and "uncertainValues" not in positive


def test_the_codes_of_the_sign_are_told_apart():
    codes = CFG["plausibleRanges"]["sign"]["codes"]
    every = [code for kind, listed in codes.items() for code in listed]
    assert len(every) == len(set(every)) and set(codes) == {"signed", "change", "absent", "present"}


@pytest.mark.parametrize("site,name,value,unit", [("Patient", "Body Mass Index", 0.0, "kg/m2"), ("Unspecified", "Heart Rate", 0.0, "1/min")])
def test_a_measurement_that_no_page_shows_does_not_make_the_report_incomplete(site, name, value, unit):
    report = report_of(every_head(), with_measurement_of(site, name, value, unit, {}))
    assert report["noAbnormality"] is True and "impossibleValues" not in report


def test_the_french_text_changes_the_decimal_point_of_the_number_only():
    report = report_of(every_head(), with_measurement_of("Left Ventricle", "L.V. Heart Rate", 0.04, "{H.B.}/min", {}))
    assert "valeur impossible écartée : L.V. Heart Rate 0,04 {H.B.}/min" in report["noAbnormalityText"]["fr"]


def test_the_rules_of_the_sign_are_told_apart():
    """Each list says what the measurement is; a size is a size also at a site that can be absent."""
    for name, site, value, unit, impossible in (
            ("Diameter", "Inferior Vena Cava", -1.0, "cm", True), ("Heart Rate", "Inferior Vena Cava", 0.0, "1/min", True),
            ("Deceleration Time", "Mitral Valve", 160.0, "ms", False), ("Volume Change", "Left Ventricle", 0.0, "ml", False),
            ("LV Mean Gradient", "Left Ventricle", -5.0, "mmHg", True), ("Diameter", "Aorta", 0.0, "cm", True)):
        assert er.cannot_be_true({"site": site, "measurement": name, "value": value, "unit": unit}, CFG) is impossible, name


def test_the_thresholds_version():
    assert CFG["version"] == "2026-12-25.13"


@pytest.mark.parametrize("version,name,value,unit", [
    *((version, "Other", 0.0, "%") for version in BEFORE),
    *((version, *case) for version in BEFORE[:2] for case in (("Other", -3.0, "cm"), ("Interventricular Septum Thickening", -12.0, "%")))])
def test_an_earlier_report_with_an_unexplained_sign_keeps_the_value_and_is_not_drawn_as_normal(version, name, value, unit):
    drawn = page({"result": stored_by(version, "Left Ventricle", name, value, unit)})
    assert drawn != "refused" and not reassuring(drawn) and "impossible value" not in drawn
    assert f"negative or zero value not verified: {name} {value:.4g} {unit}" in drawn and drawn.count(name) == 3  # its row too


@pytest.mark.parametrize("version", BEFORE[:2])
@pytest.mark.parametrize("name,value,unit", [("Deceleration Time", -180.0, "ms"), ("Cardiac Output", 0.0, "l/min")])
@pytest.mark.parametrize("lvef", [62.0, 32.0])
def test_a_report_that_rests_on_a_value_without_a_row_does_not_show_an_impossible_one(version, name, value, unit, lvef):
    stored = without_rows(version, lvef=lvef)
    entry = {"site": "Left Ventricle", "measurement": name, "value": value, "unit": er._unit_display(unit)}
    rows = next(section for section in stored["structuredReport"]["sections"] if section["id"] == "lv")["measured"]
    rows.insert(0, {"label": er._measurement_label(entry), **entry, "display": er.format_value(value, entry["unit"], er._digits_for(entry["unit"]))})
    drawn = page({"result": stored})
    assert drawn != "refused" and not reassuring(drawn)
    assert ("measured values not verifiable in this stored report" in drawn) is (lvef < 50)
    said = "impossible value left out" if value else "negative or zero value not verified"  # nothing says that the output is not regurgitant
    assert f"{said}: {name} {value:.4g}" in drawn and drawn.count(name) == 2
    assert (er._measurement_label(entry) in drawn) is (value == 0)  # the value that is not verified keeps its row


@pytest.mark.parametrize("version", BEFORE)
def test_a_stored_report_drawn_with_the_rules_of_today_has_their_version(version):
    from utils import stored_report
    wrong = stored_by(version, "Mitral Valve", "Deceleration Time", -180.0, "ms")
    right = stored_by(version, "Mitral Valve", "Deceleration Time", 180.0, "ms")
    assert stored_report.rebuilt(wrong, wrong["structuredReport"])["thresholdsVersion"] == CFG["version"]
    assert stored_report.rebuilt(right, right["structuredReport"])["thresholdsVersion"] == version
    assert f"Thresholds {CFG['version']}:" in page({"result": wrong}) and f"Thresholds {version}:" in page({"result": right})


@pytest.mark.parametrize("site,name,value,unit,more", [*UNCERTAIN_SIGN, *(case for case in WRONG_SIGN if case[4])])
def test_a_report_with_such_a_value_is_drawn_again(site, name, value, unit, more):
    result = json.loads(json.dumps(answer(with_measurement_of(site, name, value, unit, more))))
    assert page({"result": result}) != "refused"


@pytest.mark.parametrize("heads", [
    {"no_disease_at_all": {"type": "classification", "called": True}},
    {"aortic_regurgitation_grade": {"type": "ordinal", "grade": "nothing to see"}}])
def test_a_list_of_findings_with_a_name_that_is_not_of_the_model_is_refused(heads):
    result = {**answer(), "structuredReport": None}
    result["predictions"] = {**result["predictions"], "allHeads": heads}
    result["reportNotAssessed"] = {"text": er.NOT_ASSESSED, "aiFlagged": er._flagged_without_thresholds("EchoAlign", result), "complete": False}
    assert result["reportNotAssessed"]["aiFlagged"] and page({"result": result}) == "refused"


# ------------------------------------------------------------------- a stored result whose report could not be made


FIXTURES = __import__("pathlib").Path(__file__).parent / "fixtures"


def without_a_report(result):
    """The stored result when ``structured_report`` gave none (logic._handle_json_output)."""
    result = {**copy.deepcopy(result), "structuredReport": None}
    return {**result, "reportNotAssessed": json.loads(json.dumps(er.not_assessed("EchoAlign", {"predictions": result["predictions"]})))}


def test_the_invented_result_has_the_outputs_of_the_release():
    import logic
    assert len(every_head()) == 53 and list(KEY_HEADS) == logic.KEY_HEADS


@pytest.mark.parametrize("normal", [True, False])
def test_a_result_with_every_output_of_the_release_and_no_report_is_drawn(normal):
    stored = without_a_report(answer(normal=normal))
    drawn = page({"result": stored})
    assert er.NOT_ASSESSED["en"] in drawn and not reassuring(drawn) and ("Mitral stenosis" in drawn) is not normal
    for key, head in (("CAD", classification("lvh")), ("lvh", {**classification("lvh"), "grade": "severe"})):
        changed = copy.deepcopy(stored)
        changed["predictions"]["allHeads"][key] = head
        assert page({"result": changed}) == "refused"


@pytest.mark.parametrize("version", ["0.1.10", "0.1.11", "0.1.12", "0.1.13"])
def test_a_result_of_every_version_without_a_report_is_drawn(version):
    """0.1.10 has the shape of 0.1.6 to 0.1.9: no reportNotAssessed; its page is made from the outputs."""
    for case in json.loads((FIXTURES / f"stored_reports_{version}.json").read_text(encoding="utf-8")):
        result = copy.deepcopy(case["result"] if "result" in case else case["payload"]["result"])
        heads = result["predictions"].get("allHeads")
        if heads:  # the fixtures were written without these outputs, which every release stores
            heads.update({key: classification(key) for key in NOT_USED if key not in heads})
            result["predictions"]["keyHeads"] = {key: copy.deepcopy(heads[key]) for key in KEY_HEADS}
        if result.get("reportNotAssessed"):
            assert er.NOT_ASSESSED["en"] in page({"result": result}), case["name"]
        if version == "0.1.10":
            result.pop("structuredReport", None)
            assert page({"result": result}) != "refused", case["name"]
        else:
            drawn = page({"result": without_a_report(result)})
            assert er.NOT_ASSESSED["en"] in drawn and not reassuring(drawn), case["name"]


@pytest.mark.parametrize("measured", [None, measured_values()], ids=["no SR", "SR"])
def test_a_stored_report_of_another_model_or_of_nothing_is_refused(measured):
    foreign = {"keyHeads": {}, "summary": {}, "allHeads": {"CAD": {"type": "classification", "called": True}}}
    report = json.loads(json.dumps(er.build_report("EchoAlign", {"predictions": foreign}, measured)))
    assert page({"result": {"predictions": foreign, "structuredReport": report, "reportNotAssessed": None}}) == "refused"
    empty = {"keyHeads": {}, "summary": {}, "allHeads": {}}
    report = json.loads(json.dumps(er.build_report("EchoAlign", {"predictions": empty}, None)))
    assert page({"result": {"predictions": empty, "structuredReport": report, "reportNotAssessed": None}}) == "refused"


# ------------------------------------------------------------------- what decided that a shown value is impossible


@pytest.mark.parametrize("site,name,value,unit,more", [
    ("Right Ventricle", "Variation de surface VD", 0.0, "%", {"code": "79936-1"}), ("Right Ventricle", "RV Area Change", 0.0, "%", {"code": "79936-1"}),
    ("Aortic Valve", "Volume Flow", 0.0, "ml/s", {"flowDirection": "Antegrade Flow"}),
    ("Right Ventricle", "Other", -5.0, "unknown", {"code": "79936-1"})])  # its unit has no limit, and it is impossible all the same
def test_a_report_with_an_impossible_value_has_what_decided_it_and_is_drawn(site, name, value, unit, more):
    stored = answer(with_measurement_of(site, name, value, unit, more))
    item = stored["structuredReport"]["impossibleValues"][0]
    if item["quantity"] is None:
        assert item["site"] == site and {key: item[key] for key in more} == more
    drawn = page({"result": stored})
    assert "impossible value left out" in drawn and not reassuring(drawn)
    if item["quantity"] is None and verdict_without(item, more) != "impossible":
        for key in more:
            changed = copy.deepcopy(stored)
            del changed["structuredReport"]["impossibleValues"][0][key]
            assert page({"result": changed}) == "refused"


def verdict_without(item, more):
    return er.verdict({"site": item["site"], "measurement": item["name"]["en"], "value": item["value"], "unit": item["unit"]}, CFG)


@pytest.mark.parametrize("site,name,value,unit,more", UNCERTAIN_SIGN)
def test_a_value_that_nothing_explains_cannot_be_moved_to_the_impossible_ones(site, name, value, unit, more):
    stored = answer(with_measurement_of(site, name, value, unit, more))
    report = stored["structuredReport"]
    item = report["uncertainValues"][0]
    assert item["site"] == site and {key: item[key] for key in more} == more and "refused" != page({"result": stored})
    as_impossible = json.loads(json.dumps(er.build_report("EchoAlign", without_report(stored), with_measurement_of(site, name, value, unit, more))))
    home = next(section for section in report["sections"] if any(row.get("measurement") == name and row["value"] == value for row in section["measured"]))

    def changed(row, uncertain, impossible):
        again = json.loads(json.dumps(as_impossible))
        rows = next(section for section in again["sections"] if section["id"] == home["id"])["measured"]
        if row:
            rows[:] = [one for one in rows if not (one.get("measurement") == name and one["value"] == value)]
        if uncertain:
            del again["uncertainValues"]
        if impossible:
            again["impossibleValues"] = [item]
            text = again["noAbnormalityText"]
            again["noAbnormalityText"] = {"en": text["en"].replace("negative or zero value not verified", "impossible value left out"),
                                          "fr": text["fr"].replace("valeur négative ou nulle non vérifiée", "valeur impossible écartée")}
        return page({"result": {**stored, "structuredReport": again}})

    assert changed(True, True, True) == changed(False, True, False) == changed(True, False, False) == changed(False, True, True) == "refused"


# ------------------------------------------------------------------- the sign is judged in one way everywhere


HIDDEN = [("Aortic Valve", "Volume Flow", "ml/s", {"code": "33878-0", "method": "Antegrade Doppler"}), ("Left Ventricle", "Other", "cm", {"mode": "Regurgitant PISA"}),
          ("Left Ventricle", "Other", "cm", {"method": "Antegrade"}), ("Left Ventricle", "Other", "cm", {"view": "Antegrade view"}),
          ("Left Ventricle", "Other", "cm", {"cardiacPhase": "Retrograde phase"})]


@pytest.mark.parametrize("site,name,unit,more", HIDDEN)
def test_a_zero_with_a_word_of_flow_in_its_method_is_not_normal(site, name, unit, more):
    report = report_of(every_head(), with_measurement_of(site, name, 0.0, unit, more))
    assert report["noAbnormality"] is False and not er.reassures(report)
    assert [item["name"]["en"] for item in report["uncertainValues"]] == [name] and "impossibleValues" not in report


def test_property_a_measurement_and_its_row_are_judged_in_the_same_way():
    """Every shown measurement is right, or is in one of the two lists; its row says the same as the measurement."""
    import random
    rng, flows = random.Random(11), ["Antegrade Flow", "Regurgitant Flow", "Antegrade", "Regurgitant PISA", "Retrograde", "Doppler", None, None]
    names = [case[1] for case in [*WRONG_SIGN, *RIGHT_SIGN, *UNCERTAIN_SIGN]] + ["Other", "Volume Flow", "Mean Gradient", "Effective Orifice Area", "Antegrade Area"]
    codes = [code for listed in CFG["plausibleRanges"]["sign"]["codes"].values() for code in listed] + ["00000-0"] * 100
    units = [*CFG["plausibleRanges"]["units"], "cm2", "ml", "m2", "l/min", ""]
    seen = {"impossible": 0, "uncertain": 0, None: 0}
    for number in range(3000):
        more = {key: rng.choice(flows) for key in ("method", "flowDirection", "cardiacPhase", "mode", "view")}
        entry = {"site": rng.choice(["Aortic Valve", "Left Ventricle", "Mitral Valve", "Inferior Vena Cava", "Pulmonic Valve", "Pericardium"]),
                 "measurement": rng.choice(names), "code": rng.choice(codes), "unit": rng.choice(units), "value": rng.choice([0.0, 0.0, 0.001, -0.5, 3.0]),
                 **{key: text for key, text in more.items() if text}}
        rows = [row for some in er._measured_rows({"measurements": [entry], "summary": {}}, CFG).values() for row in some if not row.get("derived")]
        assert len(rows) == 1 and er.verdict(entry, CFG) == er.verdict(rows[0], CFG) and er._is_graded(entry, CFG) == er._is_graded(rows[0], CFG), entry
        seen[er.verdict(entry, CFG)] += 1
        if number % 10 or er._is_graded(entry, CFG) or er._unit_limit(entry, CFG) is None:
            continue
        for earlier in (False, True):
            report = er.build_report("EchoAlign", {"predictions": stored_predictions()}, sr_result([dict(entry)]), None, earlier_rows=earlier)
            listed = {key: [item["name"]["en"] for item in report.get(key, [])] for key in ("impossibleValues", "uncertainValues")}
            said = er.verdict(entry, CFG)
            assert listed == {"impossibleValues": [entry["measurement"]] * (said == "impossible"), "uncertainValues": [entry["measurement"]] * (said == "uncertain")}, entry
            assert said is None or not er.reassures(report)
    assert min(seen.values()) > 50


@pytest.mark.parametrize("value", [-3.0, 0.0])
@pytest.mark.parametrize("name,listed", [("Left Ventricle Internal Systolic Dimension", "impossibleValues"), ("Other", "uncertainValues")])
def test_the_last_check_refuses_a_shown_value_that_no_list_names(monkeypatch, name, listed, value):
    sr = with_measurement_of("Left Ventricle", name, value, "cm", {})
    assert listed in report_of(every_head(), sr)
    good = er.build_report("EchoAlign", {"predictions": stored_predictions()}, sr_result([]))
    good["sections"][0]["measured"] = er._measured_rows({"measurements": [sr["measurements"][-1]], "summary": {}}, CFG)["lv"]
    assert "neither" in er.contradiction(good, CFG)
    monkeypatch.setattr(er, "uncertain_values", lambda rows, cfg: [])
    if listed == "uncertainValues":
        with pytest.raises(ValueError, match="neither"):
            er.build_report("EchoAlign", {"predictions": stored_predictions()}, sr)


@pytest.mark.parametrize("version", BEFORE)
@pytest.mark.parametrize("method", ["Antegrade Doppler", "Antegrade Flow"])
def test_an_earlier_zero_flow_with_a_word_of_flow_is_not_drawn_as_normal(version, method):
    stored = stored_by(version, "Aortic Valve", "Volume Flow", 0.0, "ml/s", f"Aortic Valve volume Flow ({method})")
    if version == BEFORE[2]:  # 0.1.13 stored where the word is
        row = next(row for section in stored["structuredReport"]["sections"] for row in section["measured"] if row.get("measurement") == "Volume Flow")
        row["flowDirection" if method == "Antegrade Flow" else "method"] = method
    drawn = page({"result": stored})
    assert drawn != "refused" and not reassuring(drawn) and "Volume Flow 0 mL/s" in drawn.replace("ml/s", "mL/s")


def test_a_stored_result_with_a_foreign_copy_is_refused():
    for change in ({"CAD": classification("lvh", True)}, None, ["x"]):
        stored = answer()
        assert reassuring(page({"result": stored}))
        keys = stored["predictions"]["keyHeads"]
        stored["predictions"]["keyHeads"] = {**keys, **change} if isinstance(change, dict) else change
        assert page({"result": stored}) == "refused"
        assert er.foreign_outputs("EchoAlign", stored, CFG) is (change is not None)


def test_a_result_without_outputs_and_without_a_reason_is_refused():
    failed = {"text": dict(er.NOT_ASSESSED), "aiFlagged": [], "complete": False}
    for more in ({}, {"skipReason": "BOGUS"}):
        assert page({"result": {"predictions": {"summary": {}, "keyHeads": {}, "allHeads": {}, **more}, "structuredReport": None, "reportNotAssessed": failed}}) == "refused"


@pytest.mark.parametrize("change", [{"site": "Unspecified"}, {"site": "Patient"}, {"site": None}, {"site": 123}, {"site": ""}, {"code": 7}, {"code": ""}, {"flowDirection": ["x"]}, "site"])
def test_an_impossible_value_that_no_report_names_is_refused(change):
    stored = answer(with_measurement_of("Left Ventricle", "Heart Rate", 0.0, "1/min", {}))
    assert page({"result": stored}) != "refused"
    item = stored["structuredReport"]["impossibleValues"][0]
    if change == "site":
        del item["site"]
    else:
        item.update(change)
    assert page({"result": stored}) == "refused"
    with pytest.raises(ValueError, match="calls impossible"):
        main.stored_report._impossible(stored["structuredReport"], CFG)


# ------------------------------------------------------------------- the older stored reports: nothing is guessed


HOLES = [("Tricuspid Valve", "Peak Gradient", -5.0, "mmHg", "Tricuspid Valve peak Gradient (Regurgitant Flow, Doppler Pulsed Wave)"),
         ("Tricuspid Valve", "Peak Gradient", -5.0, "mmHg", "Tricuspid Valve peak Gradient (Proximal Isovelocity Surface Area, Regurgitant Flow)"),
         ("Left Ventricle", "Other", 0.0, "cm", "Other (Regurgitant PISA)"), ("Left Ventricle", "Other", 0.0, "cm", "Other (Regurgitant Flow)"),
         ("Left Ventricle", "Left Ventricle Internal Systolic Dimension", 0.0, "cm", "Left Ventricle Internal Systolic Dimension (Retrograde phase)"),
         ("Aortic Valve", "Volume Flow", 0.0, "ml/s", "Aortic Valve volume Flow (Antegrade Doppler)"),
         ("Mitral Valve", "Effective Orifice Area", 0.0, "cm2", "Effective Orifice Area (Flow Convergence, Regurgitant Flow)"),
         ("Left Ventricle", "Other", 9999.0, "cm", "Other"), ("Left Ventricle", "Other", 9999.0, "mm", "Other")]


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1"])
@pytest.mark.parametrize("site,name,value,unit,label", HOLES)
def test_a_value_of_an_older_report_is_not_cleared_by_its_label(version, site, name, value, unit, label):
    drawn = page({"result": stored_by(version, site, name, value, unit, label)})
    assert drawn != "refused" and not reassuring(drawn)
    impossible = value < 0 or value > 500
    assert ("impossible value left out" in drawn) is impossible and ("negative or zero value not verified" in drawn) is not impossible


def test_a_length_in_mm_is_drawn_as_it_was_and_not_read_today():
    for version in BEFORE[:2]:
        assert reassuring(page({"result": stored_by(version, "Left Ventricle", "Other", 12.0, "mm")}))
    assert not reassuring(page({"result": answer(with_measurement_of("Left Ventricle", "Other", 12.0, "mm", {}))}))


# (name, unit, site, whether a negative value and a 0 can be, by the code, the unit and the name alone); written here by hand.
SHOWN = [("Other", "cm", "Left Ventricle", False, False), ("Peak Gradient", "mmHg", "Tricuspid Valve", False, True), ("Other", "m/s", "Left Ventricle", True, True),
         ("Basal Septal Longitudinal Strain", "%", "Left Ventricle", True, True), ("Effective Orifice Area", "cm2", "Mitral Valve", False, False),
         ("Volume Flow", "ml/s", "Aortic Valve", False, False), ("Left Ventricle Internal Systolic Dimension", "cm", "Left Ventricle", False, False),
         ("Regurgitant Jet Area", "cm2", "Mitral Valve", False, True), ("Heart Rate", "1/min", "Left Ventricle", False, False), ("Other", "%", "Left Ventricle", False, False),
         ("Cardiac Output", "l/min", "Left Ventricle", False, False)]
QUALIFIERS = {"method": ["Regurgitant PISA", "Antegrade Doppler", "Proximal Isovelocity Surface Area", "Flow Convergence", "Cube"], "flowDirection": ["Regurgitant Flow", "Antegrade Flow"],
              "cardiacPhase": ["Retrograde phase", "Systole"], "mode": ["Doppler Pulsed Wave", "Doppler Continuous Wave"], "view": ["Regurgitant view", "Apical four chamber"]}


def test_property_no_stored_version_is_normal_beside_a_value_that_nothing_clears():
    import random
    rng, drawn_, normal = random.Random(5), dict.fromkeys((*BEFORE, CFG["version"]), 0), dict.fromkeys((*BEFORE, CFG["version"]), 0)
    for number in range(1600):
        version = [*BEFORE, CFG["version"]][number % 4]
        name, unit, site, negative, zero = rng.choice(SHOWN)
        value = rng.choice([-3.0, 0.0, 0.0, 0.0001, 1e6, 3.0])
        more = {key: rng.choice(texts) for key, texts in QUALIFIERS.items() if rng.random() < 0.4}
        stored = stored_by(version, site, name, value, unit, er._measurement_label({"site": site, "measurement": name, **more}))
        row = next(row for section in stored["structuredReport"]["sections"] for row in section["measured"] if row.get("measurement") == name and row["value"] == value)
        if version not in BEFORE[:2]:
            row.update(more)
            if er._is_graded(row, CFG):  # the range of its quantity says what it can be
                continue
            zero = zero or "regurg" in more.get("flowDirection", "").casefold() and unit != "1/min"
        said = page({"result": stored})
        drawn_[version] += said != "refused"
        normal[version] += reassuring(said)
        right = 0.001 < value < 100 or value < 0 and negative or abs(value) < 0.001 and zero
        assert right or not reassuring(said), (version, row)
        # Refused: a graded value below its range, as before.
        assert not (right and version in BEFORE[:2]) or reassuring(said) or said == "refused" and abs(value) < 0.001, (version, row)
    assert min(normal.values()) > 80 and min(drawn_[version] for version in BEFORE) > 200


@pytest.mark.parametrize("site,name,value,unit,label", HOLES)
def test_a_report_of_0_1_10_with_such_a_value_is_not_called_normal(site, name, value, unit, label):
    """Its page does not have the measured rows: it says that they were not read, not that the exam is normal."""
    normal = 0
    for case in json.loads((FIXTURES / "stored_reports_0.1.10.json").read_text(encoding="utf-8")):
        result = copy.deepcopy(case["result"] if "result" in case else case["payload"]["result"])
        report = result.get("structuredReport") or {}
        if report.get("noAbnormality") is not True or not reassuring(page({"result": result})):
            continue
        normal += 1
        row = {"label": label, "site": site, "measurement": name, "value": value, "unit": er._unit_display(unit), "display": "x"}
        report["hasMeasured"] = True
        report["sections"][0]["measured"].insert(0, row)
        drawn = page({"result": result})
        assert drawn != "refused" and not reassuring(drawn), case["name"]
    assert normal == 4


@pytest.mark.parametrize("place", ["keyHeads", "allHeads"])
def test_a_foreign_output_is_refused_in_a_result_of_every_version(place):
    for version in ("0.1.10", "0.1.11", "0.1.12", "0.1.13"):
        for case in json.loads((FIXTURES / f"stored_reports_{version}.json").read_text(encoding="utf-8")):
            result = copy.deepcopy(case["result"] if "result" in case else case["payload"]["result"])
            for body in ({}, {"measured": measured_values()}):
                assert page({"result": result, **body}) != "refused", case["name"]
                changed = copy.deepcopy(result)
                changed["predictions"].setdefault(place, {})["CAD"] = classification("lvh", True)
                assert page({"result": changed, **body}) == "refused", case["name"]


@pytest.mark.parametrize("name,unit,change", [("", "1/min", {}), (123, "1/min", {}), ("Heart Rate", None, {}), ("Heart Rate", 7, {}), ("Left Ventricular Ejection Fraction", "%", {"site": None})])
def test_an_impossible_value_needs_a_name_a_unit_and_a_site(name, unit, change):
    item = {"source": "measured", "quantity": None, "name": {"en": name, "fr": name}, "value": 0.0, "unit": unit, "site": "Left Ventricle"}
    if change:
        del item["site"]
    with pytest.raises(ValueError, match="calls impossible"):
        main.stored_report._impossible({"impossibleValues": [item]}, CFG)



@pytest.mark.parametrize("name,value", [("Other", 9999.0), ("Left Ventricle Internal Systolic Dimension", -3.0), ("Left Ventricle Internal Systolic Dimension", 0.0)])
def test_the_last_check_refuses_an_impossible_value_in_a_section_also_when_it_is_named(name, value):
    row = er._measured_rows({"measurements": [{"site": "Left Ventricle", "measurement": name, "value": value, "unit": "cm"}], "summary": {}}, CFG)["lv"][0]
    for more in ({}, {key: [er.impossible_value("measured", None, value, "cm", CFG, name, row)] for key in ("impossibleValues", "uncertainValues")}):
        report = er.build_report("EchoAlign", {"predictions": stored_predictions()}, sr_result([]))
        report["sections"][0]["measured"] = [row]
        assert "neither" in er.contradiction({**report, **more}, CFG)


def test_every_unit_of_a_shown_value_has_a_limit():
    limits = {"cm": 500, "m/s": 15, "mmHg": 500, "%": 1000, "mL": 5000, "bpm": 1000, "1/min": 1000}
    assert {unit: CFG["plausibleRanges"]["units"][unit] for unit in limits} == limits
    for unit, limit in CFG["plausibleRanges"]["units"].items():
        assert er.cannot_be_true({"site": "Left Ventricle", "measurement": "Other", "unit": unit, "value": limit * 1.01}, CFG)


def test_every_unit_with_a_limit_has_a_class_of_sign_or_is_judged_by_name():
    """The units of the second list are those of a size and of a displacement, a strain or an integral: only the name says which."""
    ranges = CFG["plausibleRanges"]
    known = {er._unit_name(unit) for units in ranges["sign"]["units"].values() for unit in units}
    limits = {**ranges["units"], **ranges["earlierUnits"]}
    del limits["comment"]
    assert {unit for unit in limits if er._unit_name(unit) not in known} == {"%", "cm", "cm/m²", "cm/m", "J", "mm", "m"}
    for unit in limits:
        kind = next((kind for kind, units in ranges["sign"]["units"].items() if er._has_unit(units, unit)), None)
        for value in (-0.5, 0.0):
            row = {"site": "Left Ventricle", "measurement": "Other", "unit": unit, "value": value, "sourceNotStored": True}
            assert er.verdict(row, CFG) or kind == "signed" or kind == "absent" and not value, (unit, value)


def test_seconds_are_judged_as_milliseconds():
    for name in ("Deceleration Time", "Acceleration Time", "Time to Peak Longitudinal Strain", "Aortic Regurgitation Pressure Half-Time", "Ar-A Duration", "Other"):
        for value in (-0.18, 0.0, 0.0004, 0.04, 0.18):
            row = {"site": "Mitral Valve", "measurement": name, "sourceNotStored": True}
            assert er.verdict({**row, "value": value, "unit": "s"}, CFG) == er.verdict({**row, "value": value * 1000, "unit": "ms"}, CFG), (name, value)
    assert er.verdict({"site": "Mitral Valve", "measurement": "Deceleration Time", "value": -0.18, "unit": "s"}, CFG) == "impossible"
    assert er.verdict({"site": "Left Ventricle", "measurement": "Isovolumic Relaxation Time", "value": 0.04, "unit": "s"}, CFG) is None


def test_a_value_without_a_unit_and_without_a_known_name_of_an_older_report():
    row = {"site": "Left Ventricle", "measurement": "Other", "unit": "", "sourceNotStored": True}
    said = {value: ("impossible" if er.cannot_be_true({**row, "value": value}, CFG) else er.verdict({**row, "value": value}, CFG)) for value in (-1001.0, -3.0, 0.0, 3.0, 1000.0, 1001.0)}
    assert said == {-1001.0: "impossible", -3.0: "uncertain", 0.0: "uncertain", 3.0: None, 1000.0: None, 1001.0: "impossible"}
    assert er.verdict({**row, "measurement": "LVOT/AV Velocity Ratio", "value": -0.6}, CFG) == "impossible"
    assert er._unit_limit({**row, "sourceNotStored": False}, CFG) is None  # not read today


@pytest.mark.parametrize("name,value,unit,site,said", [
    ("Deceleration Time", -0.18, "s", "Mitral Valve", "impossible value"), ("Deceleration Time", 0.0, "s", "Mitral Valve", "impossible value"),
    ("Aortic Regurgitation Pressure Half-Time", 0.0, "s", "Aortic Valve", "impossible value"),
    ("Other", 999999.0, "", "Left Ventricle", "impossible value"), ("LV Mass", 1e9, "", "Left Ventricle", "impossible value"),
    ("Other", -3.0, "", "Left Ventricle", "not verified"), ("Other", 0.0, "", "Left Ventricle", "not verified")])
def test_seconds_and_values_without_a_unit_of_the_older_reports(name, value, unit, site, said):
    for version in BEFORE[:2]:
        drawn = page({"result": stored_by(version, site, name, value, unit)})
        assert drawn != "refused" and not reassuring(drawn) and said in drawn


def with_hidden_row(row, version="2026-12-22.1"):
    case = next(case for case in json.loads((FIXTURES / "stored_reports_0.1.10.json").read_text(encoding="utf-8")) if case["name"] == "normal, no measurement")
    result = copy.deepcopy(case["result"] if "result" in case else case["payload"]["result"])
    result["structuredReport"].update(hasMeasured=True, thresholdsVersion=version)
    if row:
        result["structuredReport"]["sections"][0]["measured"].insert(0, {"label": er._measurement_label(row), "display": "x", **row})
    return result


LV, AV = "Left Ventricle", "Aortic Valve"
HIDDEN_ROWS = [
    {"site": LV, "measurement": "Other", "value": 9999.0, "unit": "mm"},
    {"site": LV, "measurement": "Left Ventricle Internal End Diastolic Dimension", "value": -50.0, "unit": "cm"},
    {"site": LV, "measurement": "Left Ventricle Internal End Diastolic Dimension", "value": 0.5, "unit": "cm"},
    {"site": LV, "measurement": "Left Ventricular Ejection Fraction", "value": 0.0, "unit": "%"},
    {"site": LV, "measurement": "Left Ventricular Ejection Fraction", "value": 150.0, "unit": "%"},
    {"site": AV, "measurement": "Peak Velocity", "value": -4.6, "unit": "m/s", "label": "Aortic Valve peak Velocity (Doppler Continuous Wave)"},
    {"site": AV, "measurement": "Mean Gradient", "value": 0.0, "unit": "mmHg"},
    {"site": "Tricuspid Valve", "measurement": "Peak Gradient", "value": 0.0, "unit": "mmHg", "label": "Tricuspid Valve peak Gradient (Regurgitant Flow, Doppler Continuous Wave)"},
    {"site": LV, "measurement": "Other", "value": 0.0, "unit": "cm", "flowDirection": "Regurgitant Flow"},
    {"site": LV, "measurement": "Other", "value": -50.0, "unit": "cm", "derived": True},
    {"site": LV, "measurement": "Other", "value": 9999.0, "unit": "cm", "derived": True},
    *({"label": label, "value": value, "unit": unit, "derived": True} for label, value, unit in (
        ("LAVI (computed from the SR volume and BSA)", -20.0, "mL/m²"), ("LAVI (computed from the SR volume and BSA)", 0.0, "mL/m²"),
        ("LAVI (computed from the SR volume and BSA)", 1600.0, "mL/m²"), ("LAVI (computed from the SR volume and BSA)", 20.0, "cm"),
        ("LVEDV index (computed from the SR volume and BSA)", 6000.0, "mL/m²"), ("LVEDV index (computed from the SR volume and BSA)", True, "mL/m²"),
        ("LVEDV index (computed from the SR volume and BSA)", None, "mL/m²")))]


@pytest.mark.parametrize("version", ["2026-12-22.1", BEFORE[2], CFG["version"], None])
@pytest.mark.parametrize("row", HIDDEN_ROWS, ids=lambda row: f"{row.get('measurement', row.get('label'))} {row['value']} {row['unit']}")
def test_a_hidden_row_that_cannot_be_is_not_beside_a_normal_exam(row, version):
    drawn = page({"result": with_hidden_row(row, version)})
    assert drawn != "refused" and not reassuring(drawn)


@pytest.mark.parametrize("row", [
    None, {"site": LV, "measurement": "Left Ventricular Ejection Fraction", "value": 61.0, "unit": "%"}, {"site": "Inferior Vena Cava", "measurement": "Diameter", "value": 0.0, "unit": "cm"},
    {"site": LV, "measurement": "Global Longitudinal Strain", "value": -20.0, "unit": "%"}, {"site": LV, "measurement": "Isovolumic Relaxation Time", "value": 0.04, "unit": "s"},
    {"label": "LAVI (computed from the SR volume and BSA)", "value": 24.3, "unit": "mL/m²", "derived": True},
    {"label": "LVEDV index (computed from the SR volume and BSA)", "value": 60.0, "unit": "mL/m²", "derived": True}], ids=str)
def test_a_hidden_row_that_is_right_changes_nothing(row):
    assert reassuring(page({"result": with_hidden_row(row)}))


@pytest.mark.parametrize("change", [
    lambda p: p["allHeads"].update(CAD=classification("lvh", True)), lambda p: p["keyHeads"].update(CAD=classification("lvh", True)),
    lambda p: p["summary"].update(CAD={"called": True}), lambda p: p["summary"]["regurgitation"].update(pulmonary_regurgitation="severe"),
    lambda p: p["summary"]["aorticStenosis"].update(critical=True)])
def test_a_new_report_beside_an_output_of_another_model_is_not_assessed(change):
    predictions = stored_predictions()
    normal = copy.deepcopy(predictions)
    change(predictions)
    for measured in (None, measured_values()):
        assert er.build_report("EchoAlign", {"predictions": normal}, measured)["noAbnormality"] is True
        report = er.build_report("EchoAlign", {"predictions": predictions}, measured)
        assert report["noAbnormality"] is False and not reassures_({"structuredReport": report}) and not report["conclusionSources"]["ai"]
        assert not reassuring(CustomPredictionService.render_html(predictions, measured))
    assert page({"result": {**answer(), "predictions": predictions}}) == "refused"
