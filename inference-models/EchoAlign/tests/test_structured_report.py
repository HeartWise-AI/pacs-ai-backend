"""0.1.6 structured echo report: SR sent with the request, shared engine and thresholds. Synthetic data only."""
import copy
import json
import random
import re

import pytest
from pydicom.dataset import Dataset

from utils import echo_report
from utils.echo_sr import build_result_from_datasets


def _code(meaning):
    item = Dataset()
    item.CodeValue, item.CodingSchemeDesignator, item.CodeMeaning = "X", "99TEST", meaning
    return [item]


def _sr(tapse_mm):
    num = Dataset()
    num.ValueType = "NUM"
    num.ConceptNameCodeSequence = _code("Tricuspid Annular Plane Systolic Excursion (TAPSE)")
    value = Dataset()
    value.NumericValue = str(tapse_mm)
    unit = Dataset()
    unit.CodeValue, unit.CodingSchemeDesignator, unit.CodeMeaning = "mm", "UCUM", "mm"
    value.MeasurementUnitsCodeSequence = [unit]
    num.MeasuredValueSequence = [value]
    site = Dataset()
    site.ValueType = "CODE"
    site.ConceptNameCodeSequence = _code("Finding Site")
    site.ConceptCodeSequence = _code("Tricuspid Valve")
    container = Dataset()
    container.ValueType = "CONTAINER"
    container.ConceptNameCodeSequence = _code("Findings")
    container.ContentSequence = [site, num]
    ds = Dataset()
    ds.Modality = "SR"
    template = Dataset()
    template.TemplateIdentifier = "5200"
    ds.ContentTemplateSequence = [template]
    ds.ContentSequence = [container]
    return ds


def test_request_sr_gives_measured_values_routed_by_finding_site():
    from logic import CustomPredictionService
    measured = build_result_from_datasets([_sr(14)])
    assert measured["summary"]["tapse"]["value"] == 1.4
    heads = {"rv_systolic_dysfunction": {"type": "classification", "probability": 0.001, "threshold": 0.0043, "called": False}}
    report = CustomPredictionService.structured_report({"allHeads": heads}, measured, "M")
    rv = next(s for s in report["sections"] if s["id"] == "rv")
    assert any("TAPSE" in row["label"] for row in rv["measured"])  # Tricuspid Valve site, routed to the RV
    assert [i["line"]["en"] for i in report["conclusion"]] == [
        "Right ventricle — RV systolic dysfunction (TAPSE < 1.7 cm) (measured: TAPSE 1.4 cm)"
        " (discordant: not flagged by the AI estimate)"]


def test_no_abnormality_and_versioned_thresholds():
    report = echo_report.build_report("EchoAlign", {"predictions": {"allHeads": {}}}, None, None)
    assert echo_report.conclusion_lines(report, "fr") == ["Non évalué : ce rapport n'a pu interpréter aucun résultat"]
    assert report["noAbnormality"] is False
    cfg = json.load(open("data/echo_report_thresholds.json", encoding="utf-8"))
    assert cfg["version"] == report["thresholdsVersion"] and "ase2015" in cfg["references"]


def _rv_s_prime(measurements):
    return echo_report.measured_metrics({"measurements": measurements}).get("rvSPrime")


def test_rv_s_prime_uses_the_systolic_tissue_velocity_not_the_first_sr_entry():
    early = {"site": "Right Ventricle", "measurement": "Peak Tissue Velocity", "value": 8.0, "unit": "cm/s",
             "cardiacPhase": "Early Diastole"}
    systolic = dict(early, value=12.0, cardiacPhase="Systole")
    assert _rv_s_prime([early, systolic])["value"] == 12.0
    assert _rv_s_prime([early]) is None


def test_a_skipped_study_is_not_reported_as_normal():
    from logic import skip_result
    skipped = skip_result("TEE_NOT_SUPPORTED", "transesophageal echo (TEE) is not supported")
    report = echo_report.build_report(echo_report.MODEL_ECHOALIGN, {"predictions": skipped}, None, None)
    assert report["noAbnormality"] is False
    assert report["aiSkipped"]["code"] == "TEE_NOT_SUPPORTED"
    lines = echo_report.conclusion_lines(report, "en")
    assert lines == ["Not assessed: the AI model did not run (transesophageal echo is not supported) "
                     "and the study has no measured values"]
    assert "Aucune anomalie" not in echo_report.conclusion_lines(report, "fr")[0]


def test_json_response_keeps_the_structured_report():
    from utils.http_utils import JsonPredictionResponse
    body = JsonPredictionResponse(predictions={}, diagnosis="x", structuredReport={"schema": "s"},
                                  modelRecommendations=None).model_dump()
    assert body["structuredReport"] == {"schema": "s"}


def test_echoalign_bicuspid_still_uses_the_released_call():
    rule = next(r for r in echo_report.load_config()["aiRules"]["EchoAlign"] if r["key"] == "bicuspid_av")
    assert "minProbability" not in rule
    def bav(p, called):
        heads = {"bicuspid_av": {"type": "classification", "probability": p, "threshold": 0.0349, "called": called}}
        report = echo_report.build_report(echo_report.MODEL_ECHOALIGN, {"predictions": {"allHeads": heads}}, None, None)
        return [c for c in report["conclusion"] if c["concept"] == "bicuspid"]
    assert len(bav(0.04, True)) == 1 and "threshold 3 %" in bav(0.04, True)[0]["line"]["en"]
    assert bav(0.03, False) == []


# Synthetic grade probabilities: the named grade can be less probable than a worse one.
GRADE_PROBABILITIES = [0.2, 0.1, 0.4]
MILD, MODERATE = ("mild, moderate or severe", "légère, modérée ou sévère"), ("moderate or severe", "modérée ou sévère")
REDUCED = ("moderately or severely reduced", "modérément ou sévèrement réduite")
GRADE_II = ("grade II or III", "grade II ou III")
GRADED_LINES = [
    ("lv_enlargement_grade", "mild_enlargement", "Mild LV dilation", "Dilatation VG légère", MILD, 70),
    ("lv_enlargement_grade", "moderate_enlargement", "Moderate LV dilation", "Dilatation VG modérée", MODERATE, 50),
    ("lv_enlargement_grade", "severe_enlargement", "Severe LV dilation", "Dilatation VG sévère", MODERATE, 50),
    ("lvh_grade", "mild", "Mild LV hypertrophy", "HVG légère", MILD, 70),
    ("lvh_grade", "moderate", "Moderate LV hypertrophy", "HVG modérée", MODERATE, 50),
    ("lvh_grade", "severe", "Severe LV hypertrophy", "HVG sévère", MODERATE, 50),
    ("lv_systolic_dysfunction_grade", "mildly_reduced", "Mildly reduced LV systolic function",
     "Fonction systolique VG légèrement réduite",
     ("mildly, moderately or severely reduced", "légèrement, modérément ou sévèrement réduite"), 70),
    ("lv_systolic_dysfunction_grade", "moderately_reduced", "Moderately reduced LV systolic function",
     "Fonction systolique VG modérément réduite", REDUCED, 50),
    ("lv_systolic_dysfunction_grade", "severely_reduced", "Severely reduced LV systolic function",
     "Fonction systolique VG sévèrement réduite", REDUCED, 50),
    ("lv_diastolic_dysfunction_grade", "grade_ii", "Grade II LV diastolic dysfunction",
     "Dysfonction diastolique VG de grade II", GRADE_II, 50),
    ("lv_diastolic_dysfunction_grade", "grade_iii", "Grade III LV diastolic dysfunction",
     "Dysfonction diastolique VG de grade III", GRADE_II, 50),
    ("la_enlargement_grade", "mild", "Mild LA enlargement", "Dilatation OG légère", MILD, 70),
    ("la_enlargement_grade", "moderate", "Moderate LA enlargement", "Dilatation OG modérée", MODERATE, 50),
    ("la_enlargement_grade", "severe", "Severe LA enlargement", "Dilatation OG sévère", MODERATE, 50),
    ("aortic_regurgitation_grade", "moderate", "Moderate aortic regurgitation", "Insuffisance aortique modérée", MODERATE, 50),
    ("aortic_regurgitation_grade", "severe", "Severe aortic regurgitation", "Insuffisance aortique sévère", MODERATE, 50),
    ("mitral_regurgitation_grade", "moderate", "Moderate mitral regurgitation", "Insuffisance mitrale modérée", MODERATE, 50),
    ("mitral_regurgitation_grade", "severe", "Severe mitral regurgitation", "Insuffisance mitrale sévère", MODERATE, 50),
    ("tricuspid_regurgitation_grade", "moderate", "Moderate tricuspid regurgitation", "Insuffisance tricuspide modérée",
     MODERATE, 50),
    ("tricuspid_regurgitation_grade", "severe", "Severe tricuspid regurgitation", "Insuffisance tricuspide sévère",
     MODERATE, 50),
    ("pulmonary_hypertension_grade", "moderate", "Moderate pulmonary hypertension suspected",
     "Hypertension pulmonaire modérée suspectée", MODERATE, 50),
    ("pulmonary_hypertension_grade", "severe", "Severe pulmonary hypertension suspected",
     "Hypertension pulmonaire sévère suspectée", MODERATE, 50),
]


def _graded(key, grade, probabilities, cfg=None):
    grades = next(r for r in _ordinal_rules() if r["key"] == key)["grades"]
    if len(probabilities) > 3:  # all of them: the model stores every grade, also one that the report does not name
        probabilities = {g: probabilities.get(g, 0.0) for g in grades}
    head = {"type": "ordinal", "grade": grade, "probabilities": probabilities}
    report = echo_report.build_report("EchoAlign", {"predictions": {"allHeads": {key: head}}}, None, None, cfg)
    return [item["text"] for item in report["conclusion"]]


def _ordinal_rules():
    return [r for r in echo_report.load_config()["aiRules"]["EchoAlign"] if r["kind"] == "ordinal"]


@pytest.mark.parametrize("key,grade,en,fr,named,percent", GRADED_LINES)
def test_a_graded_line_names_the_grades_its_percentage_sums(key, grade, en, fr, named, percent):
    names = list(next(r for r in _ordinal_rules() if r["key"] == key)["positive"])
    if len(names) == 2:
        names = ["mild" if key != "lv_diastolic_dysfunction_grade" else "grade_i", *names]
    probabilities = {"normal": 0.3, **dict(zip(names, GRADE_PROBABILITIES))}
    assert _graded(key, grade, probabilities) == [{
        "en": f"{en} (AI estimate, P({named[0]}) {percent} %)",
        "fr": f"{fr} (estimation IA, P({named[1]}) {percent} %)"}]


def test_every_reported_grade_is_tested_and_in_its_own_percentage():
    reported = {(r["key"], grade) for r in _ordinal_rules() for grade in r["positive"]}
    assert reported == {(key, grade) for key, grade, *_ in GRADED_LINES}
    for rule in _ordinal_rules():
        assert set(rule["percentages"]) == set(rule["positive"])
        assert all(grade in p["sumOf"] for grade, p in rule["percentages"].items())


@pytest.mark.parametrize("probabilities", [{}, {"moderate": 0.1}, {"moderate": 0.1, "severe": None}])
def test_a_sum_that_misses_a_grade_is_not_shown(probabilities):
    assert _graded("la_enlargement_grade", "moderate", probabilities)[0]["en"] == "Moderate LA enlargement (AI estimate)"


def _moderate_la(percentages):
    """The moderate LA line with other ``percentages`` in the thresholds file (None: a file that has none)."""
    cfg = copy.deepcopy(echo_report.load_config())
    rule = next(r for r in cfg["aiRules"]["EchoAlign"] if r["key"] == "la_enlargement_grade")
    if percentages is None:
        del rule["percentages"]
    else:
        rule["percentages"] = percentages
    return _graded("la_enlargement_grade", "moderate", {"normal": 0.3, "mild": 0.2, "moderate": 0.1, "severe": 0.4}, cfg)[0]


@pytest.mark.parametrize("percentages", [
    None, {}, {"moderate": None}, {"moderate": {}},
    {"moderate": {"sumOf": [], "en": "moderate or severe", "fr": "modérée ou sévère"}},
    {"moderate": {"en": "moderate or severe", "fr": "modérée ou sévère"}},
    {"moderate": {"sumOf": ["moderate", "severe"]}},
])
def test_no_percentage_without_a_sum_and_its_name(percentages):
    assert _moderate_la(percentages) == {"en": "Moderate LA enlargement (AI estimate)",
                                         "fr": "Dilatation OG modérée (estimation IA)"}


def test_a_label_missing_in_one_language_drops_the_percentage_in_that_language_only():
    text = _moderate_la({"moderate": {"sumOf": ["moderate", "severe"], "en": "moderate or severe"}})
    assert text == {"en": "Moderate LA enlargement (AI estimate, P(moderate or severe) 50 %)",
                    "fr": "Dilatation OG modérée (estimation IA)"}


def test_the_sum_and_its_name_are_an_edit_of_the_thresholds_file():
    text = _moderate_la({"moderate": {"sumOf": ["mild", "moderate", "severe"], "en": "mild, moderate or severe",
                                      "fr": "légère, modérée ou sévère"}})
    assert text == {"en": "Moderate LA enlargement (AI estimate, P(mild, moderate or severe) 70 %)",
                    "fr": "Dilatation OG modérée (estimation IA, P(légère, modérée ou sévère) 70 %)"}


def test_the_version_is_the_same_in_the_manifest_and_the_facts():
    version = json.load(open("data/model_info.json", encoding="utf-8"))["version"]
    facts = json.load(open("data/model_facts.json", encoding="utf-8"))
    for lang in ("en", "fr"):
        assert facts[lang]["Summary"]["Version"] == version and version in facts[lang]["Changelogs"]


# How each severity starts in a line (EN, FR) and in the grades of the model.
SEVERITY = {"mild": ("mild", "lég"), "moderate": ("moderate", "modéré"), "severe": ("severe", "sév")}


def _grades_named(words, grades, lang):
    """The grades in the words of a percentage, read from the wording and not from the thresholds file."""
    if words.startswith("grade "):
        return {"grade_" + number.casefold() for number in re.findall(r"\bI+\b", words)}
    stems = [stem for stem, start in SEVERITY.items() if start[lang == "fr"] in words]
    return {grade for grade in grades if grade.startswith(tuple(stems))}


@pytest.mark.parametrize("lang", ["en", "fr"])
@pytest.mark.parametrize("rule", _ordinal_rules(), ids=lambda rule: rule["key"])
def test_property_a_percentage_is_the_probability_of_exactly_the_grades_named(rule, lang):
    draw = random.Random(132)
    grades = ["normal", *rule["positive"]]
    if len(grades) == 3:  # the mildest grade is not reported
        grades.insert(1, "grade_i" if "grade_ii" in grades else "mild")
    for grade in rule["positive"]:
        cases = [[draw.random() ** 2 for _ in grades] for _ in range(200)]
        # All of it in the worst grade: none, below 1 %, 1 % and everything.
        cases += [[1 - p] + [0.0] * (len(grades) - 2) + [p] for p in (0.0, 0.004, 0.01, 1.0)]
        for parts in cases:
            probabilities = {name: part / sum(parts) for name, part in zip(grades, parts)}
            line = _graded(rule["key"], grade, probabilities)[0][lang]
            words, percent = re.search(r"P\((.+)\) (<1|\d+) %\)$", line).groups()
            named = _grades_named(words, grades, lang)
            assert grade in named and "normal" not in named
            expected = sum(probabilities[name] for name in sorted(named)) * 100
            assert percent == ("<1" if 0 < expected < 1 else str(round(expected))), (line, probabilities)
