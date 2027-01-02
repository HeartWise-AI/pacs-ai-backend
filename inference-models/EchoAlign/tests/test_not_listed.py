"""The conclusion does not hide a highlighted row (0.1.14), an estimate that no patient can have is not read, and the results of
0.1.13 are still drawn. Invented values only, no patient data."""

import copy
import json
from pathlib import Path

import pytest

import main
from corrupted_pages import KINDS, corrupted
from invented_heads import CFG, classification, every_head, ordinal, predictions_of, regression
from logic import CustomPredictionService
from page_words import same_but_for_the_words
from report_mutations import AI_MAX, measured_values
from utils import echo_report as er

ROOT = Path(__file__).resolve().parents[1]
STORED_0_1_13 = json.loads((ROOT / "tests/fixtures/stored_reports_0.1.13.json").read_text(encoding="utf-8"))
NOT_LISTED = CFG["strings"]["abnormalNotRetained"]
MS = {"mitral_stenosis": classification("mitral_stenosis", True)}
LIMITS = {"ejection_fraction": 100.1, "rvsp": 201.0, "pa_pressure": 201.0, "transaortic_mean_gradient": 201.0,
          "transaortic_peak_gradient": 257.0, "transaortic_peak_velocity": 8.1, "aortic_root_dimension": 8.1}


def report_of(measured=None, **changed):
    return CustomPredictionService.structured_report(predictions_of(every_head(True, **changed)), measured)


def test_the_conclusion_ends_with_the_sentence_when_a_highlighted_grade_has_no_line():
    grade = {"aortic_stenosis_grade": ordinal("aortic_stenosis_grade", 3)}  # not called by the released classifier
    report = report_of(**MS, **grade)
    assert [item["concept"] for item in report["conclusion"]] == ["ms", er.NOT_LISTED]
    assert report["conclusion"][-1]["line"] == report["conclusion"][-1]["text"] == NOT_LISTED
    assert report["noAbnormality"] is False and report["noAbnormalityText"] is None
    page = CustomPredictionService.render_html(predictions_of(every_head(True, **MS, **grade)))
    assert all(__import__("html").escape(text) in page for text in report["conclusion"][-1]["detail"].values())
    alone = report_of(**grade)
    assert alone["conclusion"] == [] and alone["noAbnormalityText"] == NOT_LISTED


def test_a_note_without_a_line_gives_the_sentence_too():
    predictions = predictions_of(every_head(False))
    report = CustomPredictionService.structured_report(predictions, measured_values())
    assert any(section["notes"] for section in report["sections"]) and report["conclusion"][-1]["line"] == NOT_LISTED


def test_the_sentence_is_not_said_when_every_highlighted_row_has_a_line():
    assert [item["concept"] for item in report_of(**MS)["conclusion"]] == ["ms"]


@pytest.mark.parametrize("grade,said", [(1, True), (2, True), (3, False)])
def test_a_second_output_gives_the_sentence_only_when_it_is_worse_than_the_line(grade, said):
    report = report_of(lv_systolic_dysfunction_grade=ordinal("lv_systolic_dysfunction_grade", grade), ejection_fraction=regression("ejection_fraction", 25.0))
    marked = [row["key"] for section in report["sections"] for row in section["ai"] if row["flagged"]]
    assert len(marked) == 2 and [item["concept"] for item in report["conclusion"]] == ["lvSystolic"] + [er.NOT_LISTED] * said


@pytest.mark.parametrize("lvef,grade,said", [(35.0, 1, False), (35.0, 2, False), (35.0, 3, True), (62.0, 1, True)])
def test_a_measured_line_stands_for_a_grade_that_is_not_worse(lvef, grade, said):
    report = report_of(measured_values(lvef=lvef), lv_systolic_dysfunction_grade=ordinal("lv_systolic_dysfunction_grade", grade))
    found = [item["concept"] for item in report["conclusion"]]
    assert (er.NOT_LISTED in found or report["noAbnormalityText"] == NOT_LISTED) is said


@pytest.mark.parametrize("vmax,mg,grade,said", [(None, None, 3, False), (4.5, 50.0, 3, False), (3.5, 25.0, 3, True), (3.5, 25.0, 2, False)])
def test_a_grade_of_stenosis_is_represented_by_the_classifier_or_by_a_measured_grade(vmax, mg, grade, said):
    called = {"aortic_stenosis_classification": classification("aortic_stenosis_classification", True)} if vmax is None else {}
    report = report_of(measured_values(vmax=vmax, mg=mg) if vmax else None, **called, aortic_stenosis_grade=ordinal("aortic_stenosis_grade", grade))
    assert [item["concept"] for item in report["conclusion"]] == ["as"] + [er.NOT_LISTED] * said


@pytest.mark.parametrize("key,value", [*LIMITS.items(), ("aortic_root_dimension", 20.0)])
def test_an_estimate_that_no_patient_can_have_is_left_out_and_named(key, value):
    quantity = CFG["plausibleRanges"]["ai"]["EchoAlign"][key]
    for more in ({}, MS):
        report = report_of(**more, **{key: regression(key, value)})
        assert [(item["source"], item["quantity"], item["value"]) for item in report["impossibleValues"]] == [("ai", quantity, value)]
        assert report["noAbnormality"] is False and [item["concept"] for item in report["conclusion"]] == list({"ms": 1} if more else {})
        assert key not in [row["key"] for section in report["sections"] for row in section["ai"]]
        assert "impossible value left out" in (report["noAbnormalityText"] or report["incompleteText"])["en"]


def test_a_measured_aneurysm_keeps_the_range_of_measured_values():
    assert AI_MAX["aorticRoot"] == 8 and er._possible("aorticRoot", 11.0, CFG)


@pytest.mark.parametrize("case", STORED_0_1_13, ids=lambda case: case["name"])
def test_a_result_stored_by_0_1_13_is_drawn_as_it_was(case):
    page = main._render_stored_result({"result": copy.deepcopy(case["result"])})
    if "20 cm" in case["name"]:
        assert "impossible value left out: Aortic root 20 cm" in page and "No significant" not in page
    else:
        assert same_but_for_the_words(page, case["page"])


def test_one_fault_in_one_row_is_seen_in_the_page_of_a_stored_result():
    """A wrong number, sign, unit or margin, a value or a highlight beside another label, a reassuring class: each on its own."""
    seen, missed = set(), []
    for case in (case for case in STORED_0_1_13 if "20 cm" not in case["name"]):
        page, before = main._render_stored_result({"result": copy.deepcopy(case["result"])}), case["page"]
        assert same_but_for_the_words(page, before)
        for kind, label, fault in corrupted(page):
            seen.add(kind)
            if same_but_for_the_words(fault, before):
                missed.append((kind, label))
    assert missed == [] and seen >= KINDS


@pytest.mark.parametrize("version", ["0.1.10", "0.1.11", "0.1.12"])
def test_an_older_result_with_an_impossible_estimate_is_never_drawn_as_normal(version):
    checked = 0
    for case in json.loads((ROOT / f"tests/fixtures/stored_reports_{version}.json").read_text(encoding="utf-8")):
        payload = copy.deepcopy(case["payload"])
        heads = payload["result"]["predictions"].get("allHeads") or {}
        if "aortic_root_dimension" not in heads:
            continue
        heads["aortic_root_dimension"]["value"] = 20.0
        for section in (payload["result"].get("structuredReport") or {}).get("sections", []):
            for row in section["ai"]:
                if row["key"] == "aortic_root_dimension":
                    row.update(value=20.0, display="20.0 cm")
        checked += 1
        if payload["result"].get("reportNotAssessed"):  # it says that every output was read
            with pytest.raises(main.ResultError):
                main._render_stored_result(payload)
            continue
        page = main._render_stored_result(payload)
        assert "impossible value left out: Aortic root 20 cm" in page and "No significant" not in page, case["name"]
    assert checked >= 2
