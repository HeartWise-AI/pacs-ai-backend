"""The last item of a conclusion names the rows that it points to and says why (0.1.15). Invented values only, no patient data."""

import copy
import json
from pathlib import Path

import pytest

import main
from invented_heads import CFG, classification, every_head, ordinal, predictions_of, regression
from logic import CustomPredictionService
from report_mutations import measured_values
from utils import echo_report as er
from utils import stored_report

ROOT = Path(__file__).resolve().parents[1]
STORED = json.loads((ROOT / "tests/fixtures/stored_reports_0.1.14.json").read_text(encoding="utf-8"))
SENTENCE = CFG["strings"]["abnormalNotRetained"]
MS = {"mitral_stenosis": classification("mitral_stenosis", True)}


def report_of(measured=None, **changed):
    return CustomPredictionService.structured_report(predictions_of(every_head(True, **changed)), measured)


def pointer(report):
    item = report["conclusion"][-1]
    assert item["concept"] == er.NOT_LISTED and item["text"] == item["line"] == SENTENCE
    return item


def test_an_ejection_fraction_worse_than_the_line_of_the_grade_is_named():
    changed = {"ejection_fraction": regression("ejection_fraction", 19.7), "lv_systolic_dysfunction_grade": ordinal("lv_systolic_dysfunction_grade", 2)}
    report = report_of(**changed)
    assert report["conclusion"][0]["line"]["en"].startswith("Left ventricle — Moderately reduced LV systolic function")
    item = pointer(report)
    assert item["rows"] == [{"structure": "lv", "key": "ejection_fraction", "reason": "worseThanLine"}]
    assert item["detail"] == {
        "en": "Abnormal AI estimate(s) shown in the sections but not listed here: LV ejection fraction 19.7 % (graded worse than its line in the conclusion)",
        "fr": "Estimation(s) IA anormale(s) présentée(s) dans les sections mais non reprise(s) ici : Fraction d'éjection VG 19,7 % (grade pire que celui de sa "
              "ligne dans la conclusion)"}
    page = CustomPredictionService.render_html(predictions_of(every_head(True, **changed)))
    assert "LV ejection fraction 19.7 % (graded worse than its line in the conclusion)</em>" in page and SENTENCE["en"] not in page


@pytest.mark.parametrize("index,en,fr", [(2, "Moderate aortic stenosis grade", "Grade de sténose aortique modérée"),
                                         (3, "Severe aortic stenosis grade", "Grade de sténose aortique sévère")])
def test_a_stenosis_grade_that_the_classifier_does_not_call_is_named(index, en, fr):
    item = pointer(report_of(**MS, aortic_stenosis_grade=ordinal("aortic_stenosis_grade", index)))
    assert item["rows"] == [{"structure": "av", "key": "aortic_stenosis_grade", "reason": "notListed"}]
    assert f": {en} (no line in the conclusion)" in item["detail"]["en"] and f" : {fr} (sans ligne dans la conclusion)" in item["detail"]["fr"]


def test_a_class_is_named_by_what_the_model_found():
    item = pointer(report_of(measured_values(), **MS, lv_enlargement_grade=ordinal("lv_enlargement_grade", 3)))
    assert item["rows"] == [{"structure": "lv", "key": "lv_enlargement_grade", "reason": "sectionNote"}]
    assert ": Severe LV dilation (see the note in its section)" in item["detail"]["en"] and "Dilatation VG sévère (voir la note" in item["detail"]["fr"]


def test_the_open_clinical_decision_is_marked_and_changes_nothing():
    """IVC dilation, a pacemaker and mild pulmonary hypertension are no finding until it is taken (openDecisions)."""
    assert set(CFG["openDecisions"]["EchoAlign"]) == {"ivc_dilation", "pacemaker", "pulmonary_hypertension_grade"}
    three = {"ivc_dilation": classification("ivc_dilation", True), "pacemaker": classification("pacemaker", True),
             "pulmonary_hypertension_grade": ordinal("pulmonary_hypertension_grade", 2)}
    assert [item["concept"] for item in report_of(**MS, **three)["conclusion"]] == ["ms"]
    assert report_of(**three)["noAbnormality"] is True


@pytest.mark.parametrize("case", STORED, ids=lambda case: case["name"])
def test_a_report_stored_by_0_1_14_is_drawn_without_names(case):
    result, stored = case["result"], case["result"]["structuredReport"]
    assert stored["thresholdsVersion"] == stored_report.BEFORE_NAMES and stored_report.rebuilt(result, stored) == stored
    page = main._render_stored_result({"result": copy.deepcopy(result)})
    assert (SENTENCE["en"] in page) == bool(stored["conclusion"]) and "in the conclusion)" not in page
