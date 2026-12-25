"""\"No significant abnormality" is said only of a result that is normal and says so everywhere. The fields of invented
EchoAlign results, of the measurements sent with them and of the stored report are damaged one, two and three at a time
(report_mutations.py), and the page that is returned is compared with what the numbers of the result say. No patient data."""

import copy
import json

import pytest

import main
from invented_heads import (CFG, CUTS, GRADES, KEY_HEADS, UNITS, classification, diagnosis_of, every_head, ordinal, predictions_of,
                            regression, released, stored_predictions)
from logic import CustomPredictionService
from report_mutations import (ABNORMAL, MISSING, at, damaged, every_damage, leaves_agree, measured_values, mixed, reassuring,
                              some_damages, sr_is_normal)
from utils import echo_report as er

RULES = {rule["key"]: rule for rule in CFG["aiRules"]["EchoAlign"]}
NOT_READ = "Not assessed: some AI results could not be read"
USED = [key for key in every_head() if key != "heart_failure"]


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


def ai_is_normal(result, consistent_only=False, earlier=False):
    """Whether the outputs are complete, equal to their copies and normal, calculated without the code of the report.
    ``earlier``: as a result of 0.1.10 is drawn, in which a high pressure is only a number."""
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
                if isinstance(head["value"], bool) or abs(head["value"]) > 1e300:
                    return False
            else:
                again[key] = classification(key, probability=head["probability"])
                if isinstance(head["probability"], bool) or not 0 <= head["probability"] <= 1:
                    return False
            if set(head) != set(again[key]):
                return False
        whole = predictions_of({**again, "heart_failure": classification("heart_failure")})
        stored = {key: value for key, value in result["predictions"].items() if key in ("summary", "keyHeads")}
        clips = result["predictions"].get("clipsUsed", 1)
        return (all(leaves_agree(heads[key], again[key]) for key in USED) and leaves_agree(stored, whole)
                and all(key in heads for key in stored.get("keyHeads", {}) if key in USED)
                and result.get("diagnosis", diagnosis_of(whole)) == diagnosis_of(whole)
                and isinstance(clips, int) and not isinstance(clips, bool) and clips > 0
                and not result["predictions"].get("skipReason") and (consistent_only or
                all(again[key]["grade"] not in RULES[key]["positive"] for key in GRADES if key in RULES)
                and again["aortic_stenosis_grade"]["grade"] in ("normal", "mild")
                and not any(again[key]["called"] for key in RULES if RULES[key]["kind"] == "classification")
                and 50 <= round(again["ejection_fraction"]["value"]) <= 100
                and (earlier or all(round(again[key]["value"], 1) < 46 for key in ("rvsp", "pa_pressure")))))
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
    assert ai_is_normal(normal) and not ai_is_normal(abnormal) and sr_is_normal(measured_values()) and not sr_is_normal(measured_values(**ABNORMAL))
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
    run("one field", every_damage(base, twin), draw, lambda value: ai_is_normal(value, earlier=draw is not draw_prediction) or ai_is_normal(value, consistent_only=True)
        and "discordant, the measured values prevail" in draw(value))


def test_property_two_or_three_damaged_fields():
    base, twin = without_report(answer()), without_report(answer(normal=False))
    run("two or three fields", some_damages(base, twin, 12000, 9261), draw_prediction, ai_is_normal)
    run("two or three fields, 0.1.10", some_damages(base, twin, 4000, 9262), lambda value: page({"result": value}), lambda value: ai_is_normal(value, earlier=True))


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
    run("measurements, one field", every_damage(base, twin), lambda value: page({"result": result, "measured": value}), sr_is_normal)
    run("measurements, two or three", some_damages(base, twin, 4000, 9263), lambda value: page({"result": result, "measured": value}), sr_is_normal)


# The stored report, of this version and of 0.1.12, whose sentence does not speak of a result that was overruled.


def as_0_1_12(stored):
    return {**stored, "structuredReport": {**stored["structuredReport"], "thresholdsVersion": "2026-12-25.1"}}


def same_report(value, base):
    """Whether the report still says what it said. Another sex, or another known version of the thresholds file, gives the
    same report for this exam. A measured row that is absent is another complete SR: nothing in the report says otherwise."""
    if not isinstance(value, dict) or set(value) != set(base):
        return False
    if not all(value[key] == base[key] for key in base if key not in ("sex", "sexUnknown", "thresholdsVersion", "sections")):
        return False

    def rows(report):
        # The site is not on the page (its section and its label are). A volume that was not indexed is not graded, and the
        # report does not store the body surface area: another volume is another complete SR.
        return {section["id"]: [{key: part for key, part in row.items() if key != "site" and not (
            key in ("value", "display") and row.get("measurement") == "Left Atrium Systolic Volume")} for row in section["measured"]]
            for section in report["sections"]}

    def others(report):
        return [{key: part for key, part in section.items() if key != "measured"} for section in report["sections"]]

    try:
        return others(value) == others(base) and all(row in rows(base)[name] for name, found in rows(value).items() for row in found)
    except (KeyError, TypeError):
        return False


@pytest.mark.parametrize("version", [lambda stored: stored, as_0_1_12], ids=["0.1.13", "0.1.12"])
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
            assert er._read_head(head, er._head_specs(CFG)[key]) is not None
            assert er._read_head({**head, "grade": GRADES[key][number + side - 2], "gradeIndex": (number + side - 2) % len(GRADES[key])},
                                 er._head_specs(CFG)[key]) is None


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
    assert '<tr class="flag"><td>AS grade (released grade cuts)</td><td class="num">severe</td></tr>' in CustomPredictionService.render_html(predictions)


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
@pytest.mark.parametrize("version", [lambda stored: stored, as_0_1_12], ids=["0.1.13", "0.1.12"])
def test_a_section_that_differs_from_the_outputs_is_refused(change, version):
    stored = version(answer())
    change(stored["structuredReport"]["sections"][0])
    assert page({"result": stored}) == "refused"


@pytest.mark.parametrize("change", [{"pSevere": 1.5}, {"pAny": -0.2}, {"grade": "severe"}, {"moderateOrSevereCalled": True}, {"moderateOrSevereCalled": None}])
@pytest.mark.parametrize("version", [lambda stored: stored, as_0_1_12], ids=["0.1.13", "0.1.12"])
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


# --------------------------------------------------------------- a pressure in the band that PanEcho calls moderate


@pytest.mark.parametrize("key,name,nom", [("rvsp", "RV systolic pressure", "Pression systolique VD"),
                                          ("pa_pressure", "Pulmonary artery pressure", "Pression artérielle pulmonaire")])
def test_a_high_pressure_is_highlighted_and_is_not_a_finding(key, name, nom):
    for value, marked in ((45.9, False), (45.96, True), (46.0, True), (56.7, True)):
        heads = every_head(**{key: regression(key, value)})
        report = report_of(heads)
        row = next(row for section in report["sections"] for row in section["ai"] if row["key"] == key)
        assert report["conclusion"] == [] and row["flagged"] is marked and report["noAbnormality"] is not marked
        assert row.get("detail") == ({"en": "at or above 46 mmHg", "fr": "46 mmHg ou plus"} if marked else None)
        assert (report["noAbnormalityText"] == CFG["strings"]["abnormalNotRetained"]) is marked
        stored = answer(heads=heads)
        assert reassuring(page({"result": stored})) is not marked and page({"result": stored}) != "refused"
    overruled = report_of(heads, measured_values())
    notes = next(section["notes"] for section in overruled["sections"] if section["id"] == "rv")
    assert f"({name} at or above 46 mmHg (AI estimate: 56.7 mmHg" in notes[0]["en"] and f"({nom} : 46 mmHg ou plus (" in notes[0]["fr"]
    assert overruled["noAbnormalityText"] == CFG["strings"]["abnormalNotRetained"] and overruled["conclusion"] == []
    stored = answer(measured_values(), heads)
    assert "discordant, the measured values prevail" in page({"result": stored})


def test_a_stored_report_without_its_highlight_is_refused():
    stored = answer(heads=every_head(rvsp=regression("rvsp", 56.7)))
    for section in stored["structuredReport"]["sections"]:
        for row in section["ai"]:
            row.pop("detail", None)
            row["flagged"] = False
    assert page({"result": stored}) == "refused"


@pytest.mark.parametrize("version", ["2026-12-24.1", "2026-12-25.1"])
def test_a_high_pressure_in_an_earlier_result_is_drawn_as_it_was(version):
    """0.1.10 (no report), 0.1.11 and 0.1.12: the row without a highlight, and the sentence of that time."""
    for measured in (None, measured_values()):
        stored = answer(measured, every_head(rvsp=regression("rvsp", 56.7)))
        normal = answer(measured, every_head())["structuredReport"]
        report = stored["structuredReport"]
        report.update(thresholdsVersion=version, noAbnormality=True, noAbnormalityText=normal["noAbnormalityText"])
        for section in report["sections"]:
            section["notes"] = []
            for row in section["ai"]:
                row.pop("detail", None)
                row["flagged"] = False
        drawn = page({"result": stored})
        assert reassuring(drawn) and "46 mmHg" not in drawn and '<tr class="flag">' not in drawn
        drawn = page({"result": without_report(stored), **({"measured": measured} if measured else {})})
        assert reassuring(drawn) and "46 mmHg" not in drawn and '<tr class="flag">' not in drawn
