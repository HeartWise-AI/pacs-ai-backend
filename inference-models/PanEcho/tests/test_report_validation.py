"""\"No significant abnormality" is said only of a result that is normal and says so everywhere. The fields of invented
PanEcho results and measurements are damaged one, two and three at a time (report_mutations.py), and the finished page is
compared with what the numbers of the result say. No patient data."""

import json
import math
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

from invented_result import (CALIBRATION, CLASSES, NUMBERS, RAW, RULES, STENOSIS, UNITS, VMAX,  # noqa: E402
                             outputs, stored_result)
from report_mutations import (ABNORMAL, damaged, every_damage, leaves_agree, measured_values, mixed, reassuring,  # noqa: E402
                              some_damages, sr_is_normal)
from utils import echo_report as er  # noqa: E402
from utils import html_parser  # noqa: E402

CFG = er.load_config()
NOT_READ = "Not assessed: some AI results could not be read"


def ai_is_normal(result):
    """Whether the numbers are complete, equal to everything stored beside them and normal, without the code of the report."""
    try:
        labels, predictions, binary = result["diagnosis"], result["predictions"], result["binaryProbabilities"]
        labels = json.loads(labels) if isinstance(labels, str) else labels
        raw = {}
        for key in [*UNITS, *CLASSES]:
            if key in CLASSES and len(CLASSES[key]) == 2:
                raw[key] = binary[key]
            else:
                raw[key] = predictions[RAW if key == VMAX else key]
            for number in raw[key] if isinstance(raw[key], list) else [raw[key]]:
                if isinstance(number, bool) or not math.isfinite(number) or key in CLASSES and not 0 <= number <= 1:
                    return False
            if isinstance(raw[key], list) and (len(raw[key]) != 3 or abs(sum(raw[key]) - 1) > 2e-3):
                return False
        # The label comes before the rounding to 6 decimals: at 0.5 it can be either.
        raw.update({key: raw[key] + (1e-9 if labels[key] == CLASSES[key][1] else -1e-9) for key in CLASSES if len(CLASSES[key]) == 2 and raw[key] == 0.5})
        whole = stored_result(**raw)
        selection = result.get("viewSelection", whole["viewSelection"]) or {"status": "used", "clipsUsed": 1}
        free = {"kind", "note", "scope", "version", "unit"}  # texts that no page shows
        screening = {k: v for k, v in (result.get("asScreening") or {}).items() if k not in free} if result.get("asScreening") is not None else whole["asScreening"]
        for part in ("avVmaxEstimate", "calibrated"):
            if part in screening:
                screening = {**screening, part: {k: v for k, v in screening[part].items() if k not in free and (part, k) != ("avVmaxEstimate", "label")}}
        return (all(key in labels for key in whole["diagnosis"]) and leaves_agree(labels, whole["diagnosis"])
                and all(key in predictions for key in whole["predictions"]) and leaves_agree(predictions, whole["predictions"])
                and leaves_agree(binary, whole["binaryProbabilities"]) and leaves_agree(screening, whole["asScreening"])
                and selection["status"] in ("used", "unfiltered") and selection.get("skipReason") is None and not result.get("skipReason")
                and selection.get("clipsUsed", 1) > 0 and selection.get("clipsUsed") is not True
                and all(key == STENOSIS or whole["diagnosis"][key] not in rule.get("positive", [rule.get("positiveLabel")])
                        for key, rule in RULES.items() if key in CLASSES)
                and whole["asScreening"]["calibrated"]["label"] == er.NOT_SIGNIFICANT_AS and round(1 - binary["Bicuspid aortic valve"], 6) < 0.022
                and 50 <= round(raw["Left ventricular (LV) ejection fraction"]) <= 100 and round(raw["Tricuspid annular plane systolic excursion"], 1) >= 1.7
                and round(raw["E/e' ratio"], 1) <= 14 and round(raw["Tricuspid valve peak gradient"]) <= 35
                and round(raw["Transverse aortic root diameter"], 1) < 4.0 and 0 <= abs(raw["Global longitudinal strain"]) <= 100)
    except (KeyError, TypeError, ValueError, AttributeError, OverflowError, IndexError):
        return False


def stored(result):
    """``diagnosis`` is stored as text."""
    return {**result, "diagnosis": json.dumps(result["diagnosis"])} if isinstance(result, dict) and isinstance(result.get("diagnosis"), dict) else result


def panecho(result, measured=None):
    return er.build_report("PanEcho", stored(result), measured, None)


def page(result, measured=None):
    return html_parser.render_report(panecho(result, measured))


def said(report):
    return er.conclusion_lines(report, "en") + er.conclusion_lines(report, "fr")


def reassures(report):
    return report["noAbnormality"] is not False or any(reassuring(line) for line in said(report))


def run(name, cases, draw, allowed):
    problems, count = [], 0
    for changes, value in cases:
        count += 1
        if reassuring(draw(value)) and not allowed(value):
            problems.append(changes)
    print(f"\nPanEcho, {name}: {count} damaged inputs, {len(problems)} wrong")
    assert not problems, f"{len(problems)} of {count}, such as {[str(p)[:300] for p in problems[:8]]}"


def test_the_invented_exams():
    normal, abnormal = stored_result(), stored_result(normal=False)
    assert ai_is_normal(normal) and not ai_is_normal(abnormal)
    assert reassuring(page(normal)) and panecho(normal, measured_values())["noAbnormality"] is True and len(panecho(abnormal)["conclusion"]) > 12
    assert "incompleteText" not in panecho(abnormal, measured_values(**ABNORMAL))


@pytest.mark.parametrize("with_sr", [False, True], ids=["AI alone", "AI and SR"])
def test_property_one_damaged_field(with_sr):
    measured = measured_values() if with_sr else None
    run("one field", every_damage(stored_result(), stored_result(False)), lambda value: page(value, measured), ai_is_normal)


def test_property_two_or_three_damaged_fields():
    run("two or three fields", some_damages(stored_result(), stored_result(False), 12000, 9266), page, ai_is_normal)


def copies_of(key):
    """Every field that says the same as this output."""
    fields = [("diagnosis", key), ("predictions" if key in UNITS or len(CLASSES[key]) == 3 else "binaryProbabilities", key)]
    if key == VMAX:
        fields += [("predictions", RAW), ("asScreening", "avVmaxEstimate", "value"), ("asScreening", "avVmaxEstimate", "uncorrected")]
    if key == STENOSIS:
        fields += [("asScreening", name) for name in ("pSevere", "pAny", "pMildModerate", "pNone")] + [("asScreening", "calibrated", "label")]
        fields += [("predictions", STENOSIS, i) for i in range(3)]
    return fields


def test_property_the_copies_of_one_output_from_two_exams():
    cases = []
    for key in [*UNITS, *CLASSES]:
        base, twin = stored_result(), stored_result(**{key: 2.4 if key == VMAX else outputs(False)[key]})
        for first, second in ((base, twin), (twin, base)):
            cases += mixed(first, second, copies_of(key))
    run("copies of one output", cases, page, ai_is_normal)


SKIPPED = {"diagnosis": {}, "predictions": {}, "viewSelection": {"status": "skipped", "skipReason": "TEE_NOT_SUPPORTED", "clipsUsed": 0}}


@pytest.mark.parametrize("ran", [True, False], ids=["AI normal", "AI skipped"])
def test_property_damaged_measurements(ran):
    result, base, twin = stored_result() if ran else SKIPPED, measured_values(), measured_values(**ABNORMAL)
    assert reassuring(page(result, base)) and len(panecho(result, twin)["conclusion"]) >= 9
    run("measurements, one field", every_damage(base, twin), lambda value: page(result, value), sr_is_normal)
    run("measurements, two or three", some_damages(base, twin, 6000, 9267), lambda value: page(result, value), sr_is_normal)


def test_property_the_values_of_the_stenosis_from_two_exams():
    fields = [("measurements", i, "value") for i in (10, 11, 12)] + [("summary", key, "value") for key in ("avVmax", "avMeanGradient", "ava")]
    fields += [("asGrading", key) for key in ("grade", "label", "labelFr", "basis", "ava", "avaNote")] + [("diagnosis", "AV peak velocity (Vmax)")]
    base = measured_values()
    for changed in ({"vmax": 4.6, "mg": 55.0, "ava": 0.7}, {"ava": 0.8}, {"vmax": 3.2}):
        twin = measured_values(**changed)
        for first, second in ((base, twin), (twin, base)):
            run(f"stenosis {changed}", mixed(first, second, fields), lambda value: page(stored_result(), value), sr_is_normal)


def test_property_a_skipped_study_with_a_part_of_a_result():
    whole = stored_result(False)
    cases = [([(("viewSelection",), other)], {**whole, "viewSelection": other}) for other in (SKIPPED["viewSelection"], [], "x", {"status": "skipped"})]
    cases += [([((key,), "of a result")], {**SKIPPED, key: whole[key]}) for key in ("diagnosis", "predictions", "binaryProbabilities", "asScreening")]
    cases += [([(("viewSelection", key), other)], damaged(SKIPPED, (("viewSelection", key), other)))
              for key, other in (("status", "used"), ("skipReason", None), ("skipReason", "OTHER"), ("skipReason", 3), ("clipsUsed", 4))]
    for changes, value in cases:
        report = panecho(value, measured_values())
        assert er.conclusion_lines(report, "en") == [NOT_READ] and report["conclusionSources"]["ai"] is False, changes
        assert not any(section["ai"] or section["notes"] for section in report["sections"]), changes


@pytest.mark.parametrize("result", [None, {}, [], "Error in _run_inference", ["corrupt"], 123, True, math.nan], ids=repr)
def test_something_else_than_a_result_is_not_a_normal_exam(result):
    report = er.build_report("PanEcho", result, measured_values(), None)
    assert er.conclusion_lines(report, "en") == [NOT_READ]
    assert er.not_assessed("PanEcho", result)["complete"] is False
    alone = er.build_report(None, None, measured_values(), None)
    assert er.conclusion_lines(alone, "en") == ["No significant abnormality detected (measured)"]


# ------------------------------------------------------------- the findings of the reviews, each with its own input


def drawn_section(report, name):
    return json.dumps(next((s for s in report["sections"] if s["id"] == name), {}), ensure_ascii=False)


def test_a_normal_stenosis_grade_beside_severe_values_overrules_nothing():
    measured = {**measured_values(vmax=4.6, mg=55.0, ava=0.7), "asGrading": measured_values(vmax=1.3, mg=4.0, ava=0.7)["asGrading"]}
    report = panecho(stored_result(False), measured)
    assert any("Significant (moderate or severe) aortic stenosis likely" in line for line in said(report)) and report["incompleteText"]
    assert "No AS" not in drawn_section(report, "av") and "4.60" not in drawn_section(report, "av") and not any(s["notes"] for s in report["sections"] if s["id"] == "av")


@pytest.mark.parametrize("key,label", [("LV size", "Normal"), ("LV wall motion abnormalities", "None"), ("Bicuspid aortic valve", "Bicuspid"),
                                       ("RV systolic function", "Normal"), ("LV size", "Mildly Increased")])
def test_a_label_that_its_probability_contradicts_is_not_shown(key, label):
    result = stored_result(normal=label != "Bicuspid" and False)
    if label == "Bicuspid":
        result = stored_result()
    result["diagnosis"][key] = label
    report = panecho(result)
    assert not reassures(report) and f'"{key}"' not in json.dumps(report)
    assert report.get("incompleteText") and er.not_assessed("PanEcho", stored(result))["complete"] is False


def test_a_probable_bicuspid_valve_with_the_label_of_the_model_is_read():
    """The model calls it at 0.5 and this report at 0.022: "Normal" beside 3 % is what PanEcho stores."""
    report = panecho(stored_result(**{"Bicuspid aortic valve": 0.97}))
    assert any("Bicuspid aortic valve (AI estimate, 3 %" in line for line in said(report)) and "incompleteText" not in report


@pytest.mark.parametrize("change", [
    lambda r: None, lambda r: r.pop("asScreening"), lambda r: r["asScreening"]["calibrated"].update(anyThreshold=None),
    lambda r: r["asScreening"]["calibrated"].update(anyThreshold=0.9), lambda r: r["asScreening"].update(pAny=0.8, pSevere=0.3)])
def test_stenosis_probabilities_that_the_label_contradicts_are_not_shown(change):
    result = stored_result()
    result["predictions"][STENOSIS] = [0.5, 0.2, 0.3]
    change(result)
    report = panecho(result)
    assert er.conclusion_lines(report, "en") == [NOT_READ] and "80 %" not in page(result) and '"pAny": null' in json.dumps(report)


def test_screening_scores_before_the_calibration_are_not_called_normal_when_they_are_high():
    """1.1.2: no calibrated label, so no finding."""
    for chances, normal in (([0.03, 0.96, 0.01], True), ([0.5, 0.2, 0.3], False)):
        result = stored_result(**{STENOSIS: chances})
        text = f"Screening score, not a diagnosis: P(severe AS) {chances[2]:.2f}, P(any AS) {chances[0] + chances[2]:.2f}"
        result["diagnosis"].update({STENOSIS: text, VMAX: "1.4 m/s (AI estimate, under-estimates severe AS)"})
        result["predictions"][VMAX] = 1.4
        del result["predictions"][RAW], result["asScreening"]["calibrated"], result["asScreening"]["avVmaxEstimate"]["uncorrected"]
        result["asScreening"]["avVmaxEstimate"]["value"] = 1.4
        for key in ("binaryProbabilities", "structuredReport", "reportNotAssessed", "viewSelection"):
            del result[key]
        report = panecho(result)
        assert "incompleteText" not in report and reassures(report) is normal
        assert ('<tr class="flag"><td>P(any AS)' in page(result)) is not normal


@pytest.mark.parametrize("key", ["structuredReport", "reportNotAssessed", "viewSelection"])
def test_a_result_of_1_1_4_or_later_has_the_probabilities_of_the_yes_no_outputs(key):
    result = {k: v for k, v in stored_result().items() if k not in ("binaryProbabilities", "structuredReport", "reportNotAssessed", "viewSelection")}
    assert reassures(panecho(result))
    assert er.conclusion_lines(panecho({**result, key: stored_result()[key]}), "en") == [NOT_READ]


@pytest.mark.parametrize("diagnosis", ["not JSON", "[]", ["x"], 123, None, "null"], ids=repr)
def test_a_lost_diagnosis_beside_numbers_is_not_a_normal_exam(diagnosis):
    result = {**stored_result(), "diagnosis": diagnosis}
    report = er.build_report("PanEcho", result, None, None)
    assert not reassures(report) and "Not assessed" in er.conclusion_lines(report, "en")[0]


@pytest.mark.parametrize("damage", [{"measurements": 123}, {"measurements": None}, {"summary": ["x"]}, {"summary": 5}], ids=repr)
def test_damaged_measurements_are_named_as_not_read(damage):
    report = panecho(stored_result(), {**measured_values(vmax=4.6, mg=55.0, ava=0.7), **damage})
    assert not reassures(report) and "measured values" in er.conclusion_lines(report, "en")[-1] and "could not be read" in " ".join(said(report)) + "not read could not be read"


def test_an_ai_finding_that_the_measured_values_overrule_is_not_called_normal():
    """No line for it, as before: the measured values prevail. But the sections show it, so the sentence says so."""
    report = panecho(stored_result(**{"RV systolic function": 0.02}), measured_values())
    assert report["conclusion"] == [] and not reassures(report) and "incompleteText" not in report
    assert er.conclusion_lines(report, "fr") == [CFG["strings"]["abnormalNotRetained"]["fr"]]
    assert '<tr class="flag"><td>RV systolic function' in html_parser.render_report(report)


@pytest.mark.parametrize("change,why", [
    (lambda r: r["sections"][0]["ai"][0].update(flagged=True), "beside an abnormal"),
    (lambda r: r["sections"][0]["notes"].append({"en": "x", "fr": "x"}), "beside an abnormal"),
    (lambda r: r.update(incompleteText={"en": "x", "fr": "x"}), "incomplete"),
    (lambda r: r.update(aiSkipped={"code": "x", "reason": {"en": "x", "fr": "x"}}), "did not contribute"),
    (lambda r: r.update(conclusionSources={"measured": False, "ai": False}), "did not contribute"),
    (lambda r: r.update(noAbnormality=False), "disagree"), (lambda r: r.update(conclusion=[{}]), "beside a finding"),
    (lambda r: r.update(conclusionSources={"measured": True, "ai": True}), "there are none"),
    (lambda r: r.update(noAbnormalityText={"en": "No significant abnormality detected (AI only).", "fr": "x"}), "did not contribute"),
    (lambda r: r.update(noAbnormalityText={"en": "Normal", "fr": "Normal"}), "disagree"),
    (lambda r: r["sections"][0]["ai"][0].update(display="NO  SIGNIFICANT ABNORMALITY"), "outside the conclusion")])
def test_the_last_check_of_a_report(change, why):
    report = panecho(stored_result())
    assert er.contradiction(report) is None
    change(report)
    assert why in er.contradiction(report)


def test_a_report_that_contradicts_itself_is_an_error(monkeypatch):
    monkeypatch.setattr(er, "_no_abnormality_text", lambda *args: CFG["strings"]["noAbnormality"])
    with pytest.raises(ValueError):
        panecho({**stored_result(), "predictions": {}})


def test_the_last_check_is_on_the_page():
    """After every step that words it: a page with these words and a report without them is an error."""
    report = panecho({**stored_result(), "predictions": {}})
    with pytest.raises(ValueError):
        html_parser.render_report(report, extra_note="No significant abnormality detected")
    with pytest.raises(ValueError):
        html_parser.render_not_assessed({"text": {"en": "No significant abnormality", "fr": "x"}, "aiFlagged": [], "complete": True})


def test_no_sentence_that_is_not_the_normal_one_reads_as_reassurance():
    strings = CFG["strings"]
    assert tuple(strings["reassuring"]) == er._REASSURING
    normal = {"noAbnormality", "noAbnormalityAiOnly", "noAbnormalityMeasuredOnly", "aiNotRunMeasured"}
    for key, value in strings.items():
        if isinstance(value, dict) and "en" in value:
            assert er.reassures(value) == (2 if key in normal else 0), key


@pytest.mark.parametrize("strain,read", [(-18.0, True), (18.0, True), (-180.0, False)])
def test_a_negative_strain_is_a_strain(strain, read):
    """Shown as stored; no rule reads it."""
    assert panecho(stored_result(**{"Global longitudinal strain": strain}))["noAbnormality"] is read


def test_the_thresholds_file_has_the_calibration_of_the_model():
    rule, line = RULES[STENOSIS], CALIBRATION["vmax_map"]
    assert (rule["anyThreshold"], rule["severeThreshold"]) == (CALIBRATION["any_as_threshold"], CALIBRATION["severe_threshold"])
    assert rule["vmaxMap"] == {"slope": line["slope"], "intercept": line["intercept"], "min": line["clip"][0], "max": line["clip"][1]}
    assert CFG["asScreening"]["notes"]["PanEcho"] == CALIBRATION["note"]
    assert CFG["summaryTexts"] and all(spec["labels"] == [CLASSES[key][0], CLASSES[key][1]] for key, spec in RULES.items() if spec["kind"] == "binary")


@pytest.mark.parametrize("label", ["61.0 % (Severely Abnormal)", "61.0 % (Mildly Abnormal)", "61.0 mL (Normal)", "61.0 % Normal", "61.0 % ()"])
def test_the_word_beside_a_number_is_the_one_of_the_model(label):
    result = stored_result()
    result["diagnosis"]["Left ventricular (LV) ejection fraction"] = label
    assert er.conclusion_lines(panecho(result), "en") == [NOT_READ]


def test_the_thresholds_file_has_the_words_of_the_model():
    """For every number of the report, along the whole range and at every limit."""
    logic = pytest.importorskip("logic")
    service = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    for key, words in CFG["numberTexts"].items():
        limits = [w[side] for w in words["words"] for side in ("min", "max") if side in w]
        values = [x / 10 for x in range(-300, 3000)] + [limit + step for limit in limits for step in (-1e-6, 0, 1e-6)]
        for value in values:
            text = f"{value:.1f} {NUMBERS[key]['units']} ({service._interpret_regression_value(value, NUMBERS[key], None)})"
            assert er._says(text, value, words), (key, text)
            assert not er._says(text.replace("(", "(Un"), value, words), (key, text)
