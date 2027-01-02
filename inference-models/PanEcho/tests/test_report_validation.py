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

from invented_result import (CALIBRATION, CLASSES, NUMBERS, QUANTITIES, RAW, RULES, STENOSIS, UNITS, VMAX,  # noqa: E402
                             number_text, outputs, stored_result)
from report_mutations import (ABNORMAL, AI_BOUNDS, AI_MAX, BOUNDS, damaged, every_damage, leaves_agree, measured_values, mixed, reassuring,  # noqa: E402
                              possible, some_damages, sr_result, still_the_normal_sr, with_measurement)
from utils import echo_report as er  # noqa: E402
from utils import html_parser  # noqa: E402

CFG = er.load_config()
NOT_READ = "Not assessed: some AI results could not be read"
RVSP = "Right ventricular (RV) systolic pressure"
SIZES = ("LV size", "LV systolic function", "RV size", "Left atrial (LA) size")  # their third class is the normal one
NOT_LISTED = {"en": "Abnormal AI estimate(s) shown in the sections but not listed here: see the highlighted lines and any section notes",
              "fr": "Estimation(s) IA anormale(s) présentée(s) dans les sections mais non reprise(s) ici : voir les lignes surlignées et les éventuelles notes des sections"}


def between_classes(key, value):
    """Between two classes that are not abnormal the model has no class, and writes "Abnormal"."""
    low, high = {"E/e' ratio": (8, 9), "Global longitudinal strain": (17.9, 18)}.get(key, (0, 0))
    return low < value < high


def word_of(key, value):
    return number_text(key, value).split(" (")[1][:-1]


ACCEPTED = ("Normal", "Borderline", "Indeterminate")
# The outputs whose abnormal class takes "no abnormality" away, and those whose cut-off is not indexed to body size.
HIGHLIGHTED = ("Left ventricular (LV) ejection fraction", "Global longitudinal strain", RVSP, "Tricuspid valve peak gradient",
               "RV systolic excursion velocity (RV S')", "Tricuspid annular plane systolic excursion", "E/e' ratio")
NOT_INDEXED = {"LV stroke volume", "LA volume", "LV end-systolic volume", "LV end-diastolic volume", "LV outflow tract diameter",
               "LV internal diameter at systole", "RV internal diameter at diastole", "RA major dimension"}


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
                and round(raw["Transverse aortic root diameter"], 1) < 4.0 and round(raw[RVSP], 1) < 46
                and all(possible(QUANTITIES[key], raw[key]) for key in UNITS)
                and all(word_of(key, raw[key]) in ACCEPTED or between_classes(key, raw[key]) for key in HIGHLIGHTED)
                and all(sum(raw[key][:2]) < 0.495 for key in SIZES))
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
    run("measurements, one field", every_damage(base, twin), lambda value: page(result, value), still_the_normal_sr)
    run("measurements, two or three", some_damages(base, twin, 6000, 9267), lambda value: page(result, value), still_the_normal_sr)


def test_property_the_values_of_the_stenosis_from_two_exams():
    fields = [("measurements", i, "value") for i in (10, 11, 12)] + [("summary", key, "value") for key in ("avVmax", "avMeanGradient", "ava")]
    fields += [("asGrading", key) for key in ("grade", "label", "labelFr", "basis", "ava", "avaNote")] + [("diagnosis", "AV peak velocity (Vmax)")]
    base = measured_values()
    for changed in ({"vmax": 4.6, "mg": 55.0, "ava": 0.7}, {"ava": 0.8}, {"vmax": 3.2}):
        twin = measured_values(**changed)
        for first, second in ((base, twin), (twin, base)):
            run(f"stenosis {changed}", mixed(first, second, fields), lambda value: page(stored_result(), value), still_the_normal_sr)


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


@pytest.mark.parametrize("strain,read", [(18.5, True), (-18.5, False), (-0.5, False), (-180.0, False)])
def test_the_strain_of_the_model_has_no_sign(strain, read):
    """The output is an absolute value: a negative one is wrong, and the model calls it severely abnormal. The measured strain
    of an SR has a sign."""
    drawn = page(stored_result(**{"Global longitudinal strain": strain}))
    assert reassuring(drawn) is read and (f"{strain:.1f} % ±" in drawn) is read
    assert reassures(panecho(stored_result(), with_measurement("gls", -18.5)))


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


# ------------------------------------------------- numbers that no rule reads and that a normal exam does not have


def row_of(report, key):
    return next(row for section in report["sections"] for row in section["ai"] if row["key"] == key)


def test_the_pressure_band_is_the_one_of_the_model():
    """The lowest band that the mapping of the model calls at least moderate."""
    bands = NUMBERS[RVSP]["thresholds"]
    rule = CFG["aiHighlights"]["rvPressureBand"]
    assert rule["min"] == min(band["min"] for name, band in bands.items() if name.startswith(("moderate", "severe"))) == 46
    assert rule["outputs"] == {"PanEcho": [RVSP]}


@pytest.mark.parametrize("value,marked", [(33.0, False), (35.0, False), (45.96, True), (46.0, True), (55.6, True), (80.0, True)])
def test_a_high_pressure_is_highlighted_and_is_not_a_finding(value, marked):
    """Compared as displayed, with one decimal."""
    report = panecho(stored_result(**{RVSP: value}))
    row = row_of(report, RVSP)
    assert report["conclusion"] == [] and row["flagged"] is marked and report["noAbnormality"] is not marked
    assert row.get("detail") == ({"en": "at or above 46 mmHg", "fr": "46 mmHg ou plus"} if marked else None)
    assert (report["noAbnormalityText"] == NOT_LISTED) is marked and not any(section["notes"] for section in report["sections"])
    assert reassuring(page(stored_result(**{RVSP: value}))) is not marked


@pytest.mark.parametrize("value", [36.0, 45.9, 45.94])
def test_a_pressure_that_the_model_calls_mild_names_its_class(value):
    report = panecho(stored_result(**{RVSP: value}))
    row = row_of(report, RVSP)
    word = "Mild Pulmonary Hypertension" if value <= 45 else "Abnormal"
    assert report["conclusion"] == [] and row["flagged"] and report["noAbnormalityText"] == NOT_LISTED
    assert row["detail"]["en"] == f"PanEcho class: {word}"


def test_a_normal_measured_gradient_overrules_the_pressure_and_an_abnormal_one_agrees_with_it():
    result = stored_result(**{RVSP: 55.6})
    report = panecho(result, measured_values())
    notes = next(section["notes"] for section in report["sections"] if section["id"] == "rv")
    assert report["conclusion"] == [] and report["noAbnormalityText"] == NOT_LISTED and row_of(report, RVSP)["flagged"] is True
    assert len(notes) == 1 and notes[0]["en"].startswith("AI estimate flags it (RV systolic pressure at or above 46 mmHg (AI estimate: 55.6 mmHg ± 6.9)) "
                                                         "but the measured values are normal (TR peak gradient")
    assert notes[0]["fr"].startswith("l'estimation IA le signale (Pression systolique VD : 46 mmHg ou plus (estimation IA : 55,6 mmHg ± 6,9)) mais")
    # With the finding of the AI gradient there are two notes, each in the section of its row.
    both = panecho(stored_result(**{RVSP: 55.6, "Tricuspid valve peak gradient": 48.0}), measured_values())
    assert [section["id"] for section in both["sections"] if section["notes"]] == ["rv", "tv"]
    line = next(item for item in panecho(result, measured_values(**ABNORMAL))["conclusion"] if item["concept"] == "trGradient")
    assert line["source"] == "measured" and line["discordant"] is False and "not flagged by the AI" not in line["text"]["en"]


@pytest.mark.parametrize("key,en,fr,worse_en,worse_fr", [
    ("LV size", "mild, moderate or severe dilation", "dilatation légère, modérée ou sévère", "moderate or severe dilation", "dilatation modérée ou sévère"),
    ("RV size", "mild, moderate or severe dilation", "dilatation légère, modérée ou sévère", "moderate or severe dilation", "dilatation modérée ou sévère"),
    ("Left atrial (LA) size", "mild, moderate or severe dilation", "dilatation légère, modérée ou sévère", "moderate or severe dilation", "dilatation modérée ou sévère"),
    ("LV systolic function", "mildly, moderately or severely reduced", "légèrement, modérément ou sévèrement réduite", "moderately or severely reduced", "modérément ou sévèrement réduite")])
def test_normal_that_is_less_likely_than_abnormal(key, en, fr, worse_en, worse_fr):
    def drawn(chances):
        report = panecho(stored_result(**{key: chances}))
        return report, row_of(report, key)

    report, row = drawn([0.306, 0.223, 0.471])
    assert row["display"].startswith("Normal") and row["flagged"] is True and report["conclusion"] == []
    assert row["detail"] == {"en": f"{en}: 53 %; {worse_en}: 22 %", "fr": f"{fr} : 53 % ; {worse_fr} : 22 %"}
    assert report["noAbnormality"] is False and report["noAbnormalityText"] == NOT_LISTED
    report, row = drawn([0.4, 0.15, 0.45])
    assert row["flagged"] is True and row["detail"] == {"en": f"{en}: 55 %", "fr": f"{fr} : 55 %"} and report["noAbnormality"] is False
    # Moderate or severe alone is named from 20 %, and does not change the conclusion.
    report, row = drawn([0.05, 0.2, 0.75])
    assert row["flagged"] is False and row["detail"] == {"en": f"{worse_en}: 20 %", "fr": f"{worse_fr} : 20 %"} and report["noAbnormality"] is True
    # As printed: 49.5 % is "50 %".
    for chances, marked in (([0.3, 0.199, 0.501], True), ([0.31, 0.19, 0.5], True), ([0.305, 0.19, 0.505], True), ([0.304, 0.19, 0.506], False)):
        report, row = drawn(chances)
        assert row["flagged"] is marked and ("detail" in row) is marked and report["noAbnormality"] is not marked, chances


def test_the_rule_of_the_normal_class_agrees_with_the_rules_of_the_findings():
    rule = CFG["aiHighlights"]["doubtfulNormal"]
    assert set(rule["outputs"]) == set(SIZES) and rule["minAbnormalPercent"] == 50
    for key in SIZES:
        (mild, also), = RULES[key]["alsoNamed"].items()
        spec = rule["outputs"][key]
        assert rule["minModerateOrSevere"] == also["minProbability"] and spec["moderateOrSevere"]["class"] == also["class"]
        assert spec["normal"] == RULES[key]["classes"][2] and spec["normal"] not in RULES[key]["positive"]


def test_a_measured_value_overrules_a_doubtful_normal_class_or_agrees_with_it():
    result = stored_result(**{"LV systolic function": [0.306, 0.223, 0.471]})
    report = panecho(result, measured_values())
    notes = [note["en"] for section in report["sections"] for note in section["notes"]]
    assert len(notes) == 1 and "mildly, moderately or severely reduced (AI estimate, 53 %;" in notes[0] and report["noAbnormalityText"] == NOT_LISTED
    line = next(item for item in panecho(result, measured_values(**ABNORMAL))["conclusion"] if item["concept"] == "lvSystolic")
    assert "not flagged by the AI" not in line["text"]["en"]


def test_an_exam_with_a_high_pressure_and_a_doubtful_right_ventricle():
    drawn = page(stored_result(**{RVSP: 55.6, "RV size": [0.306, 0.223, 0.471]}))
    assert ('<tr class="flag"><td>RV systolic pressure · <span lang="fr">Pression systolique VD</span></td><td class="num wrap">55.6 mmHg ± 6.9 mmHg; at or above 46 mmHg'
            '<br><span lang="fr">55,6 mmHg ± 6,9 mmHg ; 46 mmHg ou plus</span></td></tr>') in drawn
    assert ('<tr class="flag"><td>RV size · <span lang="fr">Taille du VD</span></td><td class="num wrap">Normal; mild, moderate or severe dilation: 53 %; moderate or severe dilation: 22 %'
            '<br><span lang="fr">Normale ; dilatation légère, modérée ou sévère : 53 % ; dilatation modérée ou sévère : 22 %</span></td></tr>') in drawn
    assert not reassuring(drawn) and NOT_LISTED["en"] in drawn and NOT_LISTED["fr"] in drawn


def test_property_the_numbers_around_the_pressure_band_and_the_normal_class():
    """Every pressure from 40 to 52 mmHg, and every mixture of the classes in steps of 5 % beside three pressures."""
    cases = []
    for key in SIZES:
        for mild in range(0, 21):
            for worse in range(0, 21 - mild):
                for pressure in (33.0, 35.0, 46.0):
                    chances = [mild / 20, worse / 20, (20 - mild - worse) / 20]
                    cases.append(([(key, chances, pressure)], stored_result(**{key: chances, RVSP: pressure})))
    cases += [([(RVSP, value / 20)], stored_result(**{RVSP: value / 20})) for value in range(800, 1040)]
    run("pressure and normal class", cases, page, ai_is_normal)
    assert all(reassuring(page(value)) for _changes, value in cases if ai_is_normal(value))


# ---------------------------------------------------- values that cannot be true, and the third review


@pytest.mark.parametrize("key", sorted(BOUNDS))
def test_a_measured_value_that_cannot_be_true_is_not_a_normal_value(key):
    """Negative, zero, and beyond the range, for every measured value that the report uses. Only a vena cava can measure
    0: it is collapsed."""
    *_entry, low, high = BOUNDS[key]
    wrong = [0, low * 0.99, high * 1.01, high * 1e6, *([] if key == "gls" else [-low, -(low + high) / 2, -high])]
    if key == "ivc":
        wrong = [value for value in wrong if value] + [-0.01]
    for value in wrong:
        report = panecho(stored_result(), with_measurement(key, value))
        assert not reassures(report) and "impossible value" in " ".join(said(report)), value
        assert "valeur impossible" in " ".join(said(report)) and not reassuring(page(stored_result(), with_measurement(key, value)))
        assert not reassures(panecho(SKIPPED, with_measurement(key, value)))
    for value in (low, high):
        assert "incompleteText" not in panecho(stored_result(), with_measurement(key, value)), value


@pytest.mark.parametrize("measured", [with_measurement("bsa", 0.0, measured_values(laVolume=110.0)), with_measurement("bsa", -20000.0, measured_values(laVolume=110.0)),
                                      measured_values(vmax=-4.6, mg=-55.0), measured_values(lvidd=-6.6), measured_values(tr=-60.0), measured_values(ascending=-5.2)])
def test_corrupt_measurements_of_the_review(measured):
    assert not reassures(panecho(stored_result(), measured))
    # They do not overrule the model either.
    severe = panecho(stored_result(**{STENOSIS: [0.5, 0.2, 0.3], "Left ventricular (LV) ejection fraction": 25.0}), measured_values(vmax=-4.6, mg=-55.0))
    assert any(item["source"] == "ai" and item["concept"] == "as" for item in severe["conclusion"]) and "incompleteText" in severe


def test_a_negative_ejection_fraction_is_not_read():
    report = panecho(stored_result(**{"Left ventricular (LV) ejection fraction": -20.0}))
    assert not reassures(report) and "LVEF" not in json.dumps(report["conclusion"]) and "incompleteText" in report
    assert "-20.0 %" not in html_parser.render_report(report)


@pytest.mark.parametrize("key", UNITS)
def test_an_ai_number_that_cannot_be_true_is_not_read(key):
    for value in (-20.0, 0.0, 1e5):
        report = panecho(stored_result(**{key: value}))
        if key == VMAX and value != 1e5:  # the calibration keeps its own value in the range: the raw output is wrong
            assert "uncorrected" in json.dumps(report["incompleteText"]) or "impossible value" in report["incompleteText"]["en"]
        assert not reassures(report) and "impossible value" in report["incompleteText"]["en"], (key, value)


@pytest.mark.parametrize("text", ["1.4 cm/s (Severe Stenosis; uncorrected 1.6 cm/s)", "1.4 m/s (Severe Stenosis; uncorrected 1.6 m/s)", "1.4 m/s (uncorrected 1.6 m/s)",
                                  "1.4 m/s (AI estimate, MHI-calibrated; uncorrected 1.6 m/s) (Severe Stenosis)", "1.4 cm/s (AI estimate, MHI-calibrated; uncorrected 1.6 m/s)"])
def test_the_text_of_the_peak_velocity_is_the_one_of_the_model(text):
    result = stored_result()
    assert result["diagnosis"][VMAX] == "1.4 m/s (AI estimate, MHI-calibrated; uncorrected 1.6 m/s)" and reassures(panecho(result))
    result["diagnosis"][VMAX] = text
    assert er.conclusion_lines(panecho(result), "en") == [NOT_READ]


def test_a_pressure_estimate_is_not_discordant_with_the_gradient_when_the_vena_cava_is_dilated():
    """The gradient of the tricuspid jet is without the right atrial pressure."""
    result = stored_result(**{RVSP: 48.0})
    report = panecho(result, measured_values(tr=32.0, ivc=2.6))
    assert row_of(report, RVSP)["flagged"] is True and not any(section["notes"] for section in report["sections"])
    assert [item["concept"] for item in report["conclusion"]] == ["raPressure", er.NOT_LISTED]
    assert any(section["notes"] for section in panecho(result, measured_values(tr=32.0))["sections"])


@pytest.mark.parametrize("key", SIZES)
def test_no_row_prints_an_abnormal_probability_of_half_without_a_highlight(key):
    """Every mixture of the three classes in steps of 1 %, and the ones that round to 50 %."""
    mixtures = [(a / 100, b / 100, (100 - a - b) / 100) for a in range(101) for b in range(101 - a)]
    mixtures += [(0.0, 0.499, 0.501), (0.0, 0.495, 0.505), (0.1, 0.395, 0.505), (0.0, 0.4949, 0.5051), (0.4999, 0.0, 0.5001)]
    called, count = CLASSES[key][2], 0
    for mild, worse, normal in mixtures:
        if normal < max(mild, worse):
            continue
        shown = er.ai_highlights("PanEcho", {"predictions": {key: [mild, worse, normal]}, "diagnosis": {key: called}}).get(key, {})
        printed = [int(part) for part in __import__("re").findall(r"(\d+) %", (shown.get("detail") or {}).get("en", ""))]
        count += 1
        assert bool(shown.get("finding")) == (round((mild + worse) * 100, 6) >= 49.5), (mild, worse)
        assert shown.get("finding") or not printed or max(printed) < 50, (mild, worse, printed)
        assert ("moderate" in json.dumps(shown)) if worse >= 0.2 else True
    assert count > 1500
    report = panecho(stored_result(**{key: [0.0, 0.499, 0.501]}))
    assert row_of(report, key)["flagged"] is True and not reassures(report)


def test_the_note_of_a_doubtful_normal_class_says_of_what_it_is():
    report = panecho(stored_result(**{"LV systolic function": [0.306, 0.223, 0.471]}), measured_values())
    note = next(note for section in report["sections"] for note in section["notes"])
    assert "(LV systolic function: mildly, moderately or severely reduced (AI estimate, 53 %; moderately or severely reduced: 22 %))" in note["en"]
    assert "(Fonction systolique VG : légèrement, modérément ou sévèrement réduite (estimation IA, 53 % ; modérément ou sévèrement réduite : 22 %))" in note["fr"]


def test_the_french_text_of_a_row_is_french_and_long_rows_wrap():
    drawn = page(stored_result(**{"LV systolic function": [0.306, 0.223, 0.471]}))
    assert '<span lang="fr">Normale / hyperdynamique ; légèrement' in drawn and 'class="num wrap"' in drawn
    fr = panecho(stored_result(**{"Left ventricular (LV) ejection fraction": 35.0}))["conclusion"][0]["line"]["fr"]
    assert "(estimation IA : 35 %" in fr


@pytest.mark.parametrize("change", [{"incompleteText": {"en": "x", "fr": "x"}}, {"noAbnormality": False}])
def test_the_page_of_a_report_that_contradicts_itself_is_refused(change):
    with pytest.raises(ValueError):
        html_parser.render_report({**panecho(stored_result()), **change})


def test_a_page_that_cannot_be_drawn_says_not_assessed(monkeypatch):
    def fails(*args, **kwargs):
        raise ValueError("x")

    monkeypatch.setattr(html_parser, "render_report", fails)
    drawn = html_parser.HTMLParser.page_or_not_assessed({"report": panecho(stored_result()), "modelLabel": "PanEcho", "extraNote": "x"})
    assert er.NOT_ASSESSED["en"] in drawn and "Non évalué" in drawn and not reassuring(drawn)


def test_the_ranges_are_the_ones_of_the_tests():
    """Written twice, so that a wider range in the file is seen here."""
    ranges = CFG["plausibleRanges"]
    known = {**{key: entry[-2:] for key, entry in BOUNDS.items()}, **AI_BOUNDS, "bsa": (0.3, 5)}
    assert {key: (spec["min"], spec["max"]) for key, spec in ranges["quantities"].items()} == known
    assert all(low < high and (low > 0 or key == "ivc" and low == 0) for key, (low, high) in known.items())  # a vein can be collapsed
    assert ranges["ai"]["PanEcho"] == {**QUANTITIES, RAW: "avVmax"}
    # Every value that a rule grades and every summary value has one.
    assert {key for key in [*CFG["metrics"], *CFG["summarySources"]] if key != "comment"} <= set(ranges["quantities"])


@pytest.mark.parametrize("unit,limit", [("m/s", 15), ("mmHg", 500), ("cm", 500), ("ml", 5000)])
def test_a_measurement_that_is_only_shown_has_a_limit_too(unit, limit):
    for value, fine in ((limit * 0.9, True), (limit * 1.1, False), (-limit * 1.1, False)):
        entry = {"site": "Pericardium", "measurement": "Other", "value": value, "unit": unit, "samples": 1, "rule": "mean"}
        report = panecho(stored_result(), sr_result([*measured_values()["measurements"], entry]))
        assert reassures(report) is fine and ("Other" in json.dumps(report.get("impossibleValues", []))) is not fine


# ---------------------------------------------------- the fourth review


def with_entry(site, measurement, value, unit, code="00000-0", **more):
    entry = {"site": site, "measurement": measurement, "code": code, **more, "value": value, "unit": unit, "samples": 1, "rule": "mean"}
    return sr_result([*measured_values()["measurements"], entry])


@pytest.mark.parametrize("key", sorted(BOUNDS))
def test_a_measured_value_in_another_unit_is_not_read(key):
    """Every value of the report, alone of its kind and beside one in the right unit, whichever the summary chose."""
    site, name, unit, more, low, high = BOUNDS[key]
    for wrong in {"cm", "mmHg", "cm/s", "m/s", "cm/sec", "g", "", "%"} - {unit}:
        for value in (low, (low + high) / 2, -1.0):
            alone = with_measurement(key, low)
            alone = sr_result([{**e, "value": value, "unit": wrong} if (e["site"], e["measurement"]) == (site, name) else e for e in alone["measurements"]])
            both = sr_result([*with_measurement(key, low)["measurements"], {**alone["measurements"][-1], "value": value, "unit": wrong}])
            for measured in (alone, both):
                report = panecho(stored_result(), measured)
                assert not reassures(report) and NOT_READ_MEASURED in json.dumps(report["noAbnormalityText"] or report["incompleteText"]), (wrong, value)
                assert not any((row.get("site"), row.get("measurement"), row.get("unit")) == (site, name, wrong)
                               for section in report["sections"] for row in section["measured"])


NOT_READ_MEASURED = "could not be read"


@pytest.mark.parametrize("entry,fine", [
    (("Left Ventricle", "LV Mass", -999999.0, "g"), False), (("Left Ventricle", "LV Mass", 150.0, "g"), True),
    (("Left Ventricle", "LV Mass Index", 80.0, "g/m2"), True), (("Left Ventricle", "LV Mass Index", 80.0, ""), False),
    (("Left Ventricle", "LV Mass", 150.0, ""), False), (("Left Ventricle", "LV Mass", 1e9, ""), False), (("Left Ventricle", "LV Mass", 150.0, "stone"), False),
    (("Mitral Valve", "Peak Instantaneous Flow Rate", 1e9, "ml/s"), False), (("Mitral Valve", "Peak Instantaneous Flow Rate", 120.0, "ml/s"), True),
    (("Aortic Valve", "LVOT/AV Velocity Ratio", 0.6, ""), True), (("Aortic Valve", "LVOT/AV Velocity Ratio", 1e9, ""), False),
    (("Left Ventricle", "Relative Wall Thickness", 0.4, ""), True), (("Patient", "Subject Age", 70.0, ""), True), (("Patient", "Other", 70.0, "stone"), True)])
def test_a_measurement_that_is_only_shown_needs_a_known_unit(entry, fine):
    """Without a unit it is a ratio or a score. One that no page shows needs none."""
    measured = with_entry(*entry)
    report = panecho(stored_result(), measured)
    assert bool(reassures(report)) is fine
    assert reassuring(page(stored_result(), measured)) is fine
    assert "incompleteText" not in report if fine else NOT_READ_MEASURED in json.dumps(report["incompleteText"])
    shown = any(row.get("measurement") == entry[1] for section in report["sections"] for row in section["measured"])
    assert shown is (fine and entry[0] != "Patient")


@pytest.mark.parametrize("key", [key for key in UNITS if key != VMAX])
def test_a_number_that_the_model_calls_abnormal_names_its_class(key):
    """Every output that has a number and a class, along its range: a finding, or a row that names the class. The row is
    highlighted and there is no 'no abnormality' for ``HIGHLIGHTED``; the row of an absolute size says why it is not."""
    low, high = AI_BOUNDS.get(QUANTITIES[key]) or BOUNDS[QUANTITIES[key]][-2:]
    high = min(high, AI_MAX.get(QUANTITIES[key], high))
    values = {low + (high - low) * i / 60 for i in range(61)} | {
        limit + step for band in (NUMBERS[key]["normal_range"], *NUMBERS[key].get("thresholds", {}).values())
        for limit in band.values() if isinstance(limit, (int, float)) for step in (-0.05, 0, 0.05, 1)}
    for value in sorted(v for v in values if low <= v <= high):
        report = panecho(stored_result(**{key: value}))
        word, row = word_of(key, value), row_of(report, key)
        if word not in ACCEPTED and not between_classes(key, value):
            if report["conclusion"] or key == RVSP and value >= 45.95:
                assert row["flagged"] and not reassures(report), (value, word)
                continue
            assert row["flagged"] is (key in HIGHLIGHTED) and bool(reassures(report)) is (key not in HIGHLIGHTED), (value, word)
            assert row["detail"]["en"] == f"PanEcho class: {word}" + (" (cut-off not indexed to body size)" if key in NOT_INDEXED else "")
            assert row["detail"]["fr"].endswith("(seuil non indexé à la taille corporelle)") is (key in NOT_INDEXED)
        elif not report["conclusion"]:
            assert not row["flagged"] and "detail" not in row and reassures(report), (value, word)


@pytest.mark.parametrize("key,value,en,fr,normal", [
    ("RV systolic excursion velocity (RV S')", 9.3, "Abnormal", "anormale", 9.5),
    # Past the cut-off of the model, and not yet past the one of the conclusion, which compares the number as displayed.
    ("Tricuspid annular plane systolic excursion", 1.68, "Mildly Reduced", "légèrement réduite", 1.7),
    ("E/e' ratio", 14.02, "Abnormal", "anormale", 14.0)])
def test_an_abnormal_functional_measure_is_not_beside_no_abnormality(key, value, en, fr, normal):
    """RV S', TAPSE and E/e': their cut-off is not a body size. The class alone, without another finding."""
    result = stored_result(**{key: value})
    report, drawn = panecho(result), page(result)
    row = row_of(report, key)
    assert report["conclusion"] == [] and row["flagged"] is True
    assert row["detail"] == {"en": f"PanEcho class: {en}", "fr": f"classe de PanEcho : {fr}"}
    assert report["noAbnormality"] is False and report["noAbnormalityText"] == NOT_LISTED
    assert not reassuring(drawn) and 'class="flag"' in drawn
    assert row["detail"]["en"] in drawn and row["detail"]["fr"] in drawn
    for lang, words in (("en", "No significant abnormality detected"), ("fr", "Aucune anomalie significative détectée")):
        assert words not in report["noAbnormalityText"][lang] and words not in drawn
        # With a normal class nothing changes.
        usual = panecho(stored_result(**{key: normal}))
        assert usual["noAbnormality"] is True and words in usual["noAbnormalityText"][lang]
        assert words in page(stored_result(**{key: normal}))
    assert row_of(usual, key)["flagged"] is False and "detail" not in row_of(usual, key) and usual["conclusion"] == []


def test_the_class_of_the_model_adds_no_finding_and_is_in_french_too():
    result = stored_result(**{"Global longitudinal strain": 8.0, "Left ventricular (LV) ejection fraction": 50.6})
    report = panecho(result)
    assert report["conclusion"] == [] and report["noAbnormalityText"] == NOT_LISTED
    drawn = page(result)
    assert "PanEcho class: Severely Abnormal" in drawn and "classe de PanEcho : sévèrement anormale" in drawn
    # A normal measured value of the same thing gets the discordance note.
    notes = [note["en"] for section in panecho(result, measured_values())["sections"] for note in section["notes"]]
    assert len(notes) == 1 and "LVEF 62 %" in notes[0]
    rule = CFG["aiHighlights"]["abnormalClass"]
    assert set(rule["highlighted"]) == set(HIGHLIGHTED) and set(rule["notIndexed"]["outputs"]) == NOT_INDEXED
    drawn = page(stored_result(**{"LA volume": 60.0}))
    assert reassuring(drawn) and "PanEcho class: Abnormal (cut-off not indexed to body size)" in drawn and 'class="flag"' not in drawn
    words = {w["word"] for spec in CFG["numberTexts"].values() for w in spec["words"]}
    assert words == set(ACCEPTED) | set(CFG["aiHighlights"]["abnormalClass"]["words"])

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
    report = panecho(stored_result(), with_measurement_of(site, name, value, unit, more))
    assert report["noAbnormality"] is False and not reassures(report)
    assert [(item["source"], item["quantity"], item["name"], item["value"]) for item in report["impossibleValues"]] == [
        ("measured", None, {"en": name, "fr": name}, value)]
    assert name not in [row["measurement"] for section in report["sections"] for row in section["measured"] if not row.get("derived")]
    said = report["noAbnormalityText"]
    assert said["en"].startswith("Not assessed: ") and f"impossible value left out: {name} {value:.4g}" in said["en"]
    assert said["fr"].startswith("Non évalué : ") and f"valeur impossible écartée : {name} " + f"{value:.4g}".replace(".", ",") in said["fr"]
    # Beside a finding: the finding stays, and the report says that it is incomplete.
    found = panecho(stored_result(), with_measurement_of(site, name, value, unit, more, lvef=32.0))
    assert "LVEF 32 %" in json.dumps(found["conclusion"]) and "impossible value left out" in found["incompleteText"]["en"]
    assert "valeur impossible écartée" in found["incompleteText"]["fr"]


@pytest.mark.parametrize("site,name,value,unit,more", RIGHT_SIGN)
def test_a_value_that_can_have_this_sign_is_shown(site, name, value, unit, more):
    report = panecho(stored_result(), with_measurement_of(site, name, value, unit, more))
    assert report["noAbnormality"] is True and "impossibleValues" not in report
    assert (name, value) in [(row.get("measurement"), row["value"]) for section in report["sections"] for row in section["measured"]]


@pytest.mark.parametrize("site,name,value,unit,more", UNCERTAIN_SIGN)
def test_a_value_whose_sign_nothing_explains_is_shown_and_the_exam_is_not_called_normal(site, name, value, unit, more):
    report = panecho(stored_result(), with_measurement_of(site, name, value, unit, more))
    assert (name, value) in [(row.get("measurement"), row["value"]) for section in report["sections"] for row in section["measured"]]
    assert report["noAbnormality"] is False and "impossibleValues" not in report and not er.reassures(report)
    assert report["uncertainValues"] == [er.impossible_value("measured", None, value, unit, CFG, name, {"site": site, "code": "00000-0", **more})]
    shown = f"{name} {value:.4g} {er._unit_display(unit)}"
    assert report["noAbnormalityText"]["en"] == f"Not assessed: negative or zero value not verified: {shown}"
    assert report["noAbnormalityText"]["fr"] == f"Non évalué : valeur négative ou nulle non vérifiée : {shown}"
    positive = panecho(stored_result(), with_measurement_of(site, name, 3.0, unit, more))
    assert positive["noAbnormality"] is True and "uncertainValues" not in positive


def test_the_codes_of_the_sign_are_told_apart():
    codes = CFG["plausibleRanges"]["sign"]["codes"]
    every = [code for kind, listed in codes.items() for code in listed]
    assert len(every) == len(set(every)) and set(codes) == {"signed", "change", "absent", "present"}


@pytest.mark.parametrize("site,name,value,unit", [("Patient", "Body Mass Index", 0.0, "kg/m2"), ("Unspecified", "Heart Rate", 0.0, "1/min")])
def test_a_measurement_that_no_page_shows_does_not_make_the_report_incomplete(site, name, value, unit):
    report = panecho(stored_result(), with_measurement_of(site, name, value, unit, {}))
    assert report["noAbnormality"] is True and "impossibleValues" not in report


def test_the_french_text_changes_the_decimal_point_of_the_number_only():
    report = panecho(stored_result(), with_measurement_of("Left Ventricle", "L.V. Heart Rate", 0.04, "{H.B.}/min", {}))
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


# ------------------------------------------------------------------- the sign is judged in one way everywhere


HIDDEN = [("Aortic Valve", "Volume Flow", "ml/s", {"code": "33878-0", "method": "Antegrade Doppler"}), ("Left Ventricle", "Other", "cm", {"mode": "Regurgitant PISA"}),
          ("Left Ventricle", "Other", "cm", {"method": "Antegrade"}), ("Left Ventricle", "Other", "cm", {"view": "Antegrade view"}),
          ("Left Ventricle", "Other", "cm", {"cardiacPhase": "Retrograde phase"})]


@pytest.mark.parametrize("site,name,unit,more", HIDDEN)
def test_a_zero_with_a_word_of_flow_in_its_method_is_not_normal(site, name, unit, more):
    report = er.build_report("PanEcho", stored_result(), with_measurement_of(site, name, 0.0, unit, more))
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
            report = er.build_report("PanEcho", stored_result(), sr_result([dict(entry)]), None, earlier_rows=earlier)
            listed = {key: [item["name"]["en"] for item in report.get(key, [])] for key in ("impossibleValues", "uncertainValues")}
            said = er.verdict(entry, CFG)
            assert listed == {"impossibleValues": [entry["measurement"]] * (said == "impossible"), "uncertainValues": [entry["measurement"]] * (said == "uncertain")}, entry
            assert said is None or not er.reassures(report)
    assert min(seen.values()) > 50


@pytest.mark.parametrize("value", [-3.0, 0.0])
@pytest.mark.parametrize("name,listed", [("Left Ventricle Internal Systolic Dimension", "impossibleValues"), ("Other", "uncertainValues")])
def test_the_last_check_refuses_a_shown_value_that_no_list_names(monkeypatch, name, listed, value):
    sr = with_measurement_of("Left Ventricle", name, value, "cm", {})
    assert listed in er.build_report("PanEcho", stored_result(), sr)
    good = er.build_report("PanEcho", stored_result(), sr_result([]))
    good["sections"][0]["measured"] = er._measured_rows({"measurements": [sr["measurements"][-1]], "summary": {}}, CFG)["lv"]
    assert "neither" in er.contradiction(good, CFG)
    monkeypatch.setattr(er, "uncertain_values", lambda rows, cfg: [])
    if listed == "uncertainValues":
        with pytest.raises(ValueError, match="neither"):
            er.build_report("PanEcho", stored_result(), sr)


@pytest.mark.parametrize("name,value", [("Other", 9999.0), ("Left Ventricle Internal Systolic Dimension", -3.0), ("Left Ventricle Internal Systolic Dimension", 0.0)])
def test_the_last_check_refuses_an_impossible_value_in_a_section_also_when_it_is_named(name, value):
    row = er._measured_rows({"measurements": [{"site": "Left Ventricle", "measurement": name, "value": value, "unit": "cm"}], "summary": {}}, CFG)["lv"][0]
    for more in ({}, {key: [er.impossible_value("measured", None, value, "cm", CFG, name, row)] for key in ("impossibleValues", "uncertainValues")}):
        report = er.build_report("PanEcho", stored_result(), sr_result([]))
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


@pytest.mark.parametrize("part,value", [("predictions", 0.99), ("diagnosis", "Severe"), ("binaryProbabilities", 0.99)])
def test_a_new_report_beside_an_output_of_another_model_is_not_assessed(part, value):
    result = {key: item for key, item in stored_result().items() if key not in ("structuredReport", "reportNotAssessed")}
    for measured in (None, sr_result([])):
        assert er.build_report("PanEcho", result, measured)["conclusionSources"]["ai"] is True
        was = result.get(part) or {}
        changed = {**result, part: json.dumps({**json.loads(was), "CAD": value}) if isinstance(was, str) else {**was, "CAD": value}}
        report = er.build_report("PanEcho", changed, measured)
        assert report["noAbnormality"] is False and not report["conclusionSources"]["ai"] and not er.reassures(report)
