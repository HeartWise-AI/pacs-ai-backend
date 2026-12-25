"""\"No significant abnormality" is said only of a result that was read in full. Every field of invented PanEcho results and
measurements is damaged in every way (report_mutations.py). No patient data."""

import json
import math
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

from report_mutations import (ABNORMAL, MISSING, damaged, every_damage, measured_irrelevant, measured_undetectable,  # noqa: E402
                              measured_values, some_damages)
from utils import echo_report as er  # noqa: E402

CFG = er.load_config()
MAPPING = json.loads((ROOT / "models/output_class_mapping.json").read_text(encoding="utf-8"))
STENOSIS = "Aortic valve stenosis"
VMAX = ("Aortic valve peak velocity", "Aortic valve peak velocity (uncorrected)")
REASSURING = ("No significant abnormality", "Aucune anomalie")
NORMAL_NUMBERS = {"Left ventricular (LV) ejection fraction": 61.0, "Tricuspid annular plane systolic excursion": 2.3,
                  "E/e' ratio": 7.8, "Tricuspid valve peak gradient": 21.0, "Transverse aortic root diameter": 3.4}
ABNORMAL_NUMBERS = {"Left ventricular (LV) ejection fraction": 30.0, "Tricuspid annular plane systolic excursion": 1.1,
                    "E/e' ratio": 18.0, "Tricuspid valve peak gradient": 60.0, "Transverse aortic root diameter": 5.4}


def stored_result(normal=True):
    """A PanEcho 1.3.3 result with every output of models/output_class_mapping.json."""
    diagnosis, predictions, binary = {}, {}, {}
    rules = {rule["key"]: rule for rule in CFG["aiRules"]["PanEcho"]}
    for spec in MAPPING.values():
        key, rule = spec["description"], rules.get(spec["description"], {})
        if key == STENOSIS:
            predictions[key] = [0.03, 0.96, 0.01] if normal else [0.5, 0.2, 0.3]
            continue
        if "regression" in spec:
            predictions[key] = (NORMAL_NUMBERS if normal else ABNORMAL_NUMBERS).get(key, 1.4)
            diagnosis[key] = f"{predictions[key]:.1f} {spec.get('units', '')}"
        elif rule["kind"] == "binary":
            index = rule["positiveIndex"] if not normal else 1 - rule["positiveIndex"]
            diagnosis[key] = next(k for k, v in spec.items() if v == index and k != "regression")
            binary[key] = 0.99 if index else 0.01
        else:
            called = "Normal" if normal else list(rule["positive"])[-1]
            called = called if called in rule["classes"] else rule["classes"][2]
            diagnosis[key] = called
            predictions[key] = [0.9 if c == called else 0.05 for c in rule["classes"]]
    predictions[VMAX[1]] = 1.6
    label = "No significant AS suspected" if normal else "Significant AS likely"
    mild, none, severe = predictions[STENOSIS]
    diagnosis[STENOSIS] = f"{label} (MHI-calibrated screening, not a diagnosis): P(severe AS) {severe:.2f}, P(any AS) {mild + severe:.2f}"
    return {
        "diagnosis": diagnosis, "predictions": predictions, "binaryProbabilities": binary,
        "asScreening": {"pSevere": severe, "pAny": round(mild + severe, 4), "pMildModerate": mild, "pNone": none, "kind": "screening",
                        "note": {"en": "x", "fr": "x"}, "avVmaxEstimate": {"value": 1.4, "unit": "m/s", "label": "x", "uncorrected": 1.6},
                        "calibrated": {"label": label, "severeThreshold": 0.2, "anyThreshold": 0.3, "scope": "x", "version": "x"}},
        "structuredReport": {"schema": "echo-structured-report/1"}, "reportNotAssessed": None,
        "modelRecommendations": {"en": "x", "fr": "x", "presentable": True},
        "viewSelection": {"status": "used", "skipReason": None, "totalClips": 3, "clipsUsed": 2, "viewCounts": {"A4C": 2},
                          "clips": [{"view": "A4C", "used": True}]},
    }


RULES = {rule["key"]: rule["kind"] for rule in CFG["aiRules"]["PanEcho"]}


def irrelevant(path, other):
    """The fields of a PanEcho result that the conclusion does not rest on; each one is proven by the test."""
    top, last = path[0], path[-1]
    absent = other is None or isinstance(other, str) and other == MISSING
    if top == "diagnosis" and len(path) == 2:  # the text of a number: the number itself is in predictions
        return RULES.get(last, "regression") == "regression"
    if top == "predictions" and len(path) == 2:  # shown in a section when it is there, without a cut-off
        return last not in RULES and isinstance(other, str) and other == MISSING
    if top == "asScreening":
        return (len(path) == 1 and absent  # the label is in the diagnosis too
                or len(path) > 1 and (path[1] in ("pMildModerate", "pNone", "kind", "note", "avVmaxEstimate")
                                      or last in ("severeThreshold", "anyThreshold", "scope", "version")))
    if top == "viewSelection":
        return absent if len(path) == 1 else last != "status" and (last != "skipReason" or absent)
    return top in ("structuredReport", "reportNotAssessed", "modelRecommendations")


def stored(result):
    """``diagnosis`` is stored as text."""
    return {**result, "diagnosis": json.dumps(result["diagnosis"])} if isinstance(result.get("diagnosis"), dict) else result


def said(report):
    return er.conclusion_lines(report, "en") + er.conclusion_lines(report, "fr")


def reassures(report):
    return report["noAbnormality"] is not False or any(words in line for line in said(report) for words in REASSURING)


def shows_abnormal(report):
    return any(row["flagged"] for s in report["sections"] for row in s["ai"]) or any(
        s["notes"] or "Severe" in str(s.get("measuredGrade")) for s in report["sections"])


def problem_of(build, path, other, result, measured, twin=None):
    """What is wrong with the report of a damaged input, or None. ``twin``: the same damage in the abnormal exam."""
    try:
        report = build(result, measured)
    except Exception as e:
        return f"{type(e).__name__}: {e}"
    if reassures(report) and shows_abnormal(report):
        return "a section is abnormal beside a normal conclusion"
    if twin is None:
        return "said to be normal" if reassures(report) else None
    changed, whole = twin
    return None if said(changed) == said(whole) and not changed.get("incompleteText") and reassures(report) else "not irrelevant"


def panecho(result, measured):
    return er.build_report("PanEcho", stored(result) if isinstance(result, dict) else result, measured, None)


def check(problems, count):
    assert not problems, f"{len(problems)} of {count}, such as {problems[:12]}"


@pytest.mark.parametrize("with_sr", [False, True], ids=["AI alone", "AI and SR"])
def test_property_a_damaged_result_is_never_a_normal_exam(with_sr):
    base, abnormal = stored_result(), stored_result(normal=False)
    measured = measured_values() if with_sr else None
    assert panecho(base, measured)["noAbnormality"] is True and len(panecho(abnormal, None)["conclusion"]) > 12
    problems, count = [], 0
    for path, other, result in every_damage(base):
        count += 1
        twin = None
        if irrelevant(path, other):
            twin = (panecho(damaged(abnormal, path, other), None), panecho(abnormal, None))
        problem = problem_of(panecho, path, other, result, measured, twin)
        if problem:
            problems.append((path, str(other)[:20], problem))
    print(f"\nPanEcho {'AI and SR' if with_sr else 'AI alone'}: {count} damaged results")
    check(problems, count)


@pytest.mark.parametrize("ran", [True, False], ids=["AI normal", "AI skipped"])
def test_property_damaged_measurements_are_never_a_normal_exam(ran):
    result = stored_result() if ran else {"diagnosis": {}, "predictions": {}, "viewSelection": {"status": "skipped", "skipReason": "TEE_NOT_SUPPORTED"}}
    base, abnormal = measured_values(), measured_values(**ABNORMAL)
    whole = panecho(result, abnormal)
    assert len(whole["conclusion"]) >= 9 and any(REASSURING[0] in line for line in said(panecho(result, base)))
    problems, count, unseen = [], 0, 0
    for path, other, measured in every_damage(base):
        count += 1
        if measured_undetectable(path, other):
            unseen += 1
            if shows_abnormal(panecho(result, measured)):
                problems.append((path, str(other)[:20], "abnormal"))
            continue
        twin = (panecho(result, damaged(abnormal, path, other)), whole) if measured_irrelevant(path, other) else None
        problem = problem_of(panecho, path, other, result, measured, twin)
        if problem:
            problems.append((path, str(other)[:20], problem))
    print(f"\nSR, {'AI normal' if ran else 'AI skipped'}: {count} damaged results, {unseen} of them a complete SR of other measurements or free text")
    check(problems, count)


def test_property_several_damaged_fields_are_never_a_normal_exam():
    problems = []
    for chosen, result in some_damages(stored_result(), 4000, seed=926):
        if all(irrelevant(path, other) for path, other in chosen):
            continue
        problem = problem_of(panecho, None, None, result, measured_values())
        if problem:
            problems.append((chosen, problem))
    check(problems, 4000)


@pytest.mark.parametrize("result", [None, {}, [], "Error in _run_inference", ["corrupt"], 123, True, math.nan], ids=repr)
def test_something_else_than_a_result_is_not_a_normal_exam(result):
    report = er.build_report("PanEcho", result, measured_values(), None)
    assert er.conclusion_lines(report, "en") == ["Not assessed: some AI results could not be read"]
    assert er.not_assessed("PanEcho", result)["complete"] is False
    alone = er.build_report(None, None, measured_values(), None)
    assert er.conclusion_lines(alone, "en") == ["No significant abnormality detected (measured)"]


# ------------------------------------------------------------- the findings of the review, each with its own input

SEVERE = {"label": "Severe AS (measured)", "labelFr": "Sténose aortique sévère (mesurée)", "discordant": True, "basis": []}


@pytest.mark.parametrize("grade", [None, "", 0, "SEVERE", "missing"], ids=repr)
def test_a_stenosis_label_without_its_grade_is_not_a_normal_exam(grade):
    grading = SEVERE if grade == "missing" else {**SEVERE, "grade": grade}
    report = er.build_report("PanEcho", stored(stored_result()), {"schema": "echo-sr-measurements/1", "measurements": [],
                                                                  "summary": {}, "asGrading": grading}, None)
    assert not reassures(report) and "measured values" in said(report)[0]


@pytest.mark.parametrize("change", [
    lambda m: m["asGrading"].update(grade="none"), lambda m: m["asGrading"].update(label="No AS by Doppler (measured)"),
    lambda m: m.update(asGrading=None), lambda m: m["summary"].pop("avVmax")], ids=["grade", "label", "no grading", "no Vmax"])
def test_a_stenosis_grade_that_its_values_contradict_is_not_read(change):
    measured = measured_values(vmax=4.6, mg=55.0, ava=0.7)
    change(measured)
    report = panecho(stored_result(), measured)
    assert not reassures(report) and report["incompleteText"]


@pytest.mark.parametrize("diagnosis", ["not JSON", "[]", ["x"], 123, None, "null"], ids=repr)
def test_a_lost_diagnosis_beside_numbers_is_not_a_normal_exam(diagnosis):
    report = er.build_report("PanEcho", {"diagnosis": diagnosis, "predictions": {"Left ventricular (LV) ejection fraction": 61.0}}, None, None)
    assert er.conclusion_lines(report, "en") == ["Not assessed: some AI results could not be read"]


def test_a_calibrated_label_alone_is_checked():
    report = er.build_report("PanEcho", {"asScreening": {"calibrated": {"label": "CORRUPTED_LABEL"}}}, None, None)
    assert not reassures(report)


@pytest.mark.parametrize("key", [rule["key"] for rule in CFG["aiRules"]["PanEcho"] if rule["kind"] == "binary"])
@pytest.mark.parametrize("value", [math.nan, None, "x", 1.5], ids=repr)
def test_a_yes_no_probability_that_is_not_one_is_not_read(key, value):
    result = stored_result()
    result["binaryProbabilities"][key] = value
    assert said(panecho(result, None))[0] == "Not assessed: some AI results could not be read"


@pytest.mark.parametrize("values", [[math.nan] * 3, "bad", [0.45, math.nan, 0.15], [0.5, 0.5], [0.1, 0.8, 0.1]], ids=repr)
def test_class_probabilities_that_are_damaged_or_contradict_the_label_are_not_read(values):
    result = stored_result()
    result["predictions"]["LV size"] = values
    assert said(panecho(result, None))[0] == "Not assessed: some AI results could not be read"


@pytest.mark.parametrize("chance", [1.5, -0.2])
def test_no_percentage_above_100_or_below_0(chance):
    result = stored_result(normal=False)
    result["asScreening"]["pAny"] = chance
    lines = " ".join(said(panecho(result, None)))
    assert "150 %" not in lines and "-20 %" not in lines and "Incomplete report" in lines


@pytest.mark.parametrize("damage", [{"measurements": 123}, {"measurements": None}, {"summary": ["x"]}, {"summary": 5}], ids=repr)
def test_damaged_measurements_do_not_hide_a_severe_stenosis(damage):
    report = panecho(stored_result(), {**measured_values(vmax=4.6, mg=55.0, ava=0.7), **damage})
    assert any("Severe aortic stenosis" in line for line in said(report))
    assert said(report)[-1].startswith("Rapport incomplet : ")


@pytest.mark.parametrize("broken", [None, "ai_findings"])
def test_a_report_that_fails_still_names_a_stenosis_that_only_the_screening_has(monkeypatch, broken):
    result = {**stored_result(), "asScreening": stored_result(normal=False)["asScreening"]}
    if broken:
        monkeypatch.setattr(er, broken, lambda *args, **kwargs: 1 / 0)
    failed = er.not_assessed("PanEcho", stored(result))
    assert any("aortic stenosis likely" in item["en"] for item in failed["aiFlagged"]) and failed["complete"] is False


def test_an_ai_finding_that_the_measured_values_overrule_is_not_called_normal():
    """No line for it, as before: the measured values prevail. But the sections show it, so the sentence says so."""
    result = stored_result()
    result["diagnosis"]["RV systolic function"], result["binaryProbabilities"]["RV systolic function"] = "Decreased", 0.02
    report = panecho(result, measured_values())
    assert report["conclusion"] == [] and not reassures(report) and "incompleteText" not in report
    assert er.conclusion_lines(report, "fr") == [CFG["strings"]["abnormalNotRetained"]["fr"]]


@pytest.mark.parametrize("change,why", [
    (lambda r: r["sections"][0]["ai"][0].update(flagged=True), "beside an abnormal"),
    (lambda r: r["sections"][0]["notes"].append({"en": "x", "fr": "x"}), "beside an abnormal"),
    (lambda r: r.update(incompleteText={"en": "x", "fr": "x"}), "incomplete"),
    (lambda r: r.update(aiSkipped={"code": "x"}), "did not contribute"),
    (lambda r: r.update(conclusionSources={"measured": False, "ai": False}), "did not contribute"),
    (lambda r: r.update(noAbnormality=False), "disagree"),
    (lambda r: r.update(conclusion=[{}]), "beside a finding")])
def test_the_last_check_of_a_report(change, why):
    report = panecho(stored_result(), None)
    assert er.contradiction(report) is None
    change(report)
    assert why in er.contradiction(report)


def test_a_report_that_contradicts_itself_is_an_error(monkeypatch):
    monkeypatch.setattr(er, "_no_abnormality_text", lambda *args: CFG["strings"]["noAbnormality"])
    with pytest.raises(ValueError):
        panecho({**stored_result(), "predictions": {}}, None)


@pytest.mark.parametrize("strain,read", [(-18.0, True), (18.0, True), (-180.0, False)])
def test_a_negative_strain_is_a_strain(strain, read):
    """Shown as stored; no rule reads it."""
    result = stored_result()
    result["predictions"]["Global longitudinal strain"] = strain
    assert panecho(result, None)["noAbnormality"] is read
