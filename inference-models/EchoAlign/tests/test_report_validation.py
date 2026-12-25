"""\"No significant abnormality" is said only of a result that was read in full. Every field of invented EchoAlign results,
of the measurements sent with them and of the stored report is damaged in every way (report_mutations.py). No patient data."""

import json

import pytest

from invented_heads import CFG, classification, every_head, ordinal, stored_predictions
from report_mutations import (ABNORMAL, MISSING, damaged, every_damage, measured_irrelevant, measured_undetectable,
                              measured_values, some_damages)
from utils import echo_report as er

REASSURING = ("No significant abnormality", "Aucune anomalie")
RULES = {rule["key"]: rule for rule in CFG["aiRules"]["EchoAlign"]}
SHOWN = {*RULES, *(spec["key"] for spec in CFG["aiDisplay"]["EchoAlign"]), "aortic_stenosis_grade", "transaortic_peak_velocity"}
NOT_READ = "Not assessed: some AI results could not be read"


def result(normal=True):
    return {"predictions": stored_predictions(normal), "diagnosis": "x", "modelRecommendations": {"en": "x", "fr": "x"}}


def irrelevant(path, other):
    """The fields of an EchoAlign result that the conclusion does not rest on; each one is proven by the test."""
    if path[0] != "predictions" or len(path) > 1 and path[1] != "allHeads":
        return True
    absent = isinstance(other, str) and other == MISSING
    return len(path) > 2 and path[2] not in SHOWN or len(path) == 3 and absent and path[2] not in RULES \
        or path[-1] in ("expectedGrade", "gradeIndex") or path[-1] == "unit"


def echoalign(value, measured=None, **options):
    return er.build_report("EchoAlign", value, measured, None, **options)


def said(report):
    return er.conclusion_lines(report, "en") + er.conclusion_lines(report, "fr")


def reassures(report):
    return report["noAbnormality"] is not False or any(words in line for line in said(report) for words in REASSURING)


def shows_abnormal(report):
    return any(row["flagged"] for s in report["sections"] for row in s["ai"]) or any(
        s["notes"] or "Severe" in str(s.get("measuredGrade")) for s in report["sections"])


def check(problems, count):
    assert not problems, f"{len(problems)} of {count}, such as {problems[:12]}"


def test_the_invented_exams():
    assert echoalign(result(), measured_values())["noAbnormality"] is True
    assert set(RULES) <= set(every_head()) and len(echoalign(result(False))["conclusion"]) > 15


@pytest.mark.parametrize("with_sr", [False, True], ids=["AI alone", "AI and SR"])
def test_property_a_damaged_result_is_never_a_normal_exam(with_sr):
    base, abnormal, measured = result(), result(False), measured_values() if with_sr else None
    whole, problems, count = said(echoalign(abnormal)), [], 0
    for path, other, value in every_damage(base):
        count += 1
        try:
            report = echoalign(value, measured)
            if irrelevant(path, other):
                fine = reassures(report) and said(echoalign(damaged(abnormal, path, other))) == whole
            else:
                fine = not reassures(report) and er.not_assessed("EchoAlign", value)["complete"] is False
            fine = fine and not (reassures(report) and shows_abnormal(report))
        except Exception as e:
            fine = e = f"{type(e).__name__}: {e}"
            problems.append((path, str(other)[:20], e))
            continue
        if not fine:
            problems.append((path, str(other)[:20], "irrelevant" if irrelevant(path, other) else "said to be normal"))
    print(f"\nEchoAlign, {'AI and SR' if with_sr else 'AI alone'}: {count} damaged results")
    check(problems, count)


def test_property_several_damaged_fields_are_never_a_normal_exam():
    problems = []
    for chosen, value in some_damages(result(), 4000, seed=926):
        if not all(irrelevant(path, other) for path, other in chosen) and reassures(echoalign(value, measured_values())):
            problems.append(chosen)
    check(problems, 4000)


def _page(payload):
    import main
    try:
        return main._render_stored_result(payload)
    except main.ResultError:
        return "refused"
    except Exception:  # the endpoint answers 422 as well
        return "refused"


def normal_page(page):
    return any(words in page for words in REASSURING)


def test_property_a_damaged_result_of_0_1_10_is_never_redrawn_as_normal():
    """No stored report: /inference/render-report builds the page again with the wording of that time."""
    payload = {"result": {"predictions": stored_predictions()}, "measured": measured_values()}
    assert "No significant abnormality detected (measured + AI)" in _page(payload)
    problems, count = [], 0
    for path, other, value in every_damage(payload["result"]):
        count += 1
        if not irrelevant(path, other) and normal_page(_page({**payload, "result": value})):
            problems.append((path, str(other)[:20]))
    for path, other, value in every_damage(payload["measured"]):
        count += 1
        if not (measured_irrelevant(path, other) or measured_undetectable(path, other)) and normal_page(_page({**payload, "measured": value})):
            problems.append((path, str(other)[:20]))
    print(f"\nEchoAlign redrawn as 0.1.10: {count} damaged results")
    check(problems, count)


def stored_report(measured=None, normal=True):
    from logic import CustomPredictionService
    predictions = stored_predictions(normal)
    report = CustomPredictionService.structured_report(predictions, measured)
    return json.loads(json.dumps({"predictions": predictions, "structuredReport": report, "reportNotAssessed": None}))


def text_only(path, other):
    """What a stored report shows without resting its conclusion on it: titles, labels, values and notes as text, and a
    row or a section that is not there any more."""
    if path[0] != "sections":
        return path[0] in ("model", "sex", "sexUnknown", "thresholdsVersion", "hasMeasured") or path[0] == "conclusion" and isinstance(other, list)
    if len(path) in (2, 4) and isinstance(other, str) and other == MISSING:
        return True
    if len(path) < 3:
        return False
    if path[2] in ("measured", "ai", "notes") and len(path) == 3:
        return other == []
    if path[2] in ("id", "title", "group"):
        return True
    if path[2] == "measuredGrade":
        return len(path) == 3 and (other is None or other == MISSING) or path[-1] in ("basis", "avaNote") or "basis" in path
    if path[2] == "asScreening":
        return True
    return path[-1] != "flagged"


@pytest.mark.parametrize("with_sr", [False, True], ids=["AI alone", "AI and SR"])
def test_property_a_damaged_stored_report_is_never_drawn_as_normal(with_sr):
    base = stored_report(measured_values() if with_sr else None)
    assert normal_page(_page({"result": base}))
    problems, count = [], 0
    for path, other, report in every_damage(base["structuredReport"]):
        count += 1
        if normal_page(_page({"result": {**base, "structuredReport": report}})) and not text_only(path, other):
            problems.append((path, str(other)[:20]))
    print(f"\nEchoAlign stored report, {'AI and SR' if with_sr else 'AI alone'}: {count} damaged reports")
    check(problems, count)


@pytest.mark.parametrize("change", [
    lambda r: r.update(incompleteText={"en": "Incomplete report: x", "fr": "Rapport incomplet : x"}),
    lambda r: r.update(aiSkipped={"code": "STUDY_TOO_LARGE", "reason": {"en": "x", "fr": "x"}}),
    lambda r: r.update(conclusion=[{"line": {"en": "x", "fr": "x"}}]),
    lambda r: r.update(conclusionSources={"measured": True, "ai": True}),
    lambda r: r.update(noAbnormality=False), lambda r: r["sections"][0]["ai"][0].update(flagged=True),
    lambda r: r["sections"][0]["notes"].append({"en": "x", "fr": "x"})],
    ids=["incomplete", "skipped", "a finding", "other source", "not normal", "abnormal row", "discordant"])
def test_a_stored_report_that_contradicts_itself_is_refused(change):
    import main
    stored = stored_report()
    change(stored["structuredReport"])
    with pytest.raises(main.ResultError):
        main._render_stored_result({"result": stored})


# ------------------------------------------------------------- the findings of the review, each with its own input


@pytest.mark.parametrize("grade", ["SEVERE", "3", "0", "?"])
@pytest.mark.parametrize("probabilities", ["absent", None, {"normal": 1.0}, "own name"], ids=repr)
def test_a_grade_that_the_output_does_not_have_is_not_read(grade, probabilities):
    head = {"type": "ordinal", "grade": grade}
    if probabilities != "absent":
        head["probabilities"] = {grade: 1.0} if probabilities == "own name" else probabilities
    report = echoalign({"predictions": {"allHeads": every_head(aortic_regurgitation_grade=head)}})
    assert er.conclusion_lines(report, "en") == [NOT_READ]


@pytest.mark.parametrize("key,head", [
    ("rwma", {**classification(True), "probability": 1.5}), ("rwma", {**classification(True), "threshold": -0.2}),
    ("aortic_regurgitation_grade", {**ordinal(RULES["aortic_regurgitation_grade"]["grades"], 4),
                                    "probabilities": {"normal": 0, "trace": 0, "mild": 0, "moderate": -0.5, "severe": 2.0}})])
def test_no_percentage_above_100_or_below_0(key, head):
    lines = " ".join(said(echoalign({"predictions": {"allHeads": every_head(**{key: head})}})))
    assert "150 %" not in lines and "-20 %" not in lines and "Incomplete report" in lines
    assert "Regional wall motion abnormality (AI estimate" in lines or "Severe aortic regurgitation (AI estimate)" in lines


@pytest.mark.parametrize("head", [{**classification(False), "probability": 0.9}, {**classification(True), "probability": 0.01}])
def test_a_call_that_its_own_probability_contradicts_is_not_read(head):
    assert not reassures(echoalign({"predictions": {"allHeads": every_head(rwma=head)}}))


@pytest.mark.parametrize("key", sorted(RULES))
def test_an_output_that_is_missing_is_not_a_normal_output(key):
    heads = every_head()
    del heads[key]
    assert er.conclusion_lines(echoalign({"predictions": {"allHeads": heads}}), "en") == [NOT_READ]


def test_a_stenosis_grade_that_the_classifier_does_not_call_is_not_called_normal():
    """The grade is shown in the aortic valve section. The findings are those of the released classifier, as before."""
    heads = every_head(aortic_stenosis_grade=ordinal(CFG["asScreening"]["grades"], 3))
    report = echoalign({"predictions": {"allHeads": heads}})
    assert report["conclusion"] == [] and er.conclusion_lines(report, "en") == [CFG["strings"]["abnormalNotRetained"]["en"]]


def test_values_that_were_not_read_are_not_read_twice(monkeypatch):
    from logic import CustomPredictionService
    calls = []
    monkeypatch.setattr(er, "build_report", lambda *args, **kwargs: calls.append(args) or 1 / 0)
    assert CustomPredictionService.structured_report(stored_predictions(), er.MEASURED_NOT_READ) is None and len(calls) == 1
    assert CustomPredictionService.structured_report(stored_predictions(), measured_values()) is None and len(calls) == 3
