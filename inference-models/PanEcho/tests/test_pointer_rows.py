"""The last item of a conclusion names the rows that it points to and says why (1.3.5). Invented values only, no patient data."""

import copy
import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT), str(ROOT / "tests")]

from invented_result import CFG, STENOSIS, stored_result  # noqa: E402
from report_mutations import measured_values  # noqa: E402
from utils import echo_report as er  # noqa: E402
from utils import stored_report  # noqa: E402
from utils.html_parser import HTMLParser  # noqa: E402

SENTENCE = CFG["strings"]["abnormalNotRetained"]
STORED = json.loads((ROOT / "tests/fixtures/stored_reports_1.3.4.json").read_text(encoding="utf-8"))
EF, RVSP, GLS = "Left ventricular (LV) ejection fraction", "Right ventricular (RV) systolic pressure", "Global longitudinal strain"
MR = {"Mitral valve regurgitation": [0.05, 0.9, 0.05]}


def report_of(measured=None, **changed):
    return er.build_report("PanEcho", stored_result(**changed), measured, None)


def pointer(report):
    item = report["conclusion"][-1]
    assert item["concept"] == er.NOT_LISTED
    return item


def test_a_row_without_a_line_is_named():
    item = pointer(report_of(**MR, **{RVSP: 55.6, "RV size": [0.306, 0.223, 0.471]}))
    assert item["rows"] == [{"structure": "rv", "key": RVSP, "reason": "notListed"}, {"structure": "rv", "key": "RV size", "reason": "notListed"}]
    assert item["detail"] == {
        "en": "Abnormal AI estimate(s) shown in the sections but not listed here: RV systolic pressure 55.6 mmHg (no line in the conclusion); "
              "RV size: mild, moderate or severe dilation (no line in the conclusion)",
        "fr": "Estimation(s) IA anormale(s) présentée(s) dans les sections mais non reprise(s) ici : Pression systolique VD 55,6 mmHg (sans ligne dans la "
              "conclusion) ; Taille du VD : dilatation légère, modérée ou sévère (sans ligne dans la conclusion)"}


def test_a_number_worse_than_its_line_is_named():
    item = pointer(report_of(**{EF: 25.0, "LV systolic function": [0.9, 0.05, 0.05]}))
    assert item["rows"] == [{"structure": "lv", "key": EF, "reason": "worseThanLine"}]
    assert "LV ejection fraction 25.0 % (graded worse than its line in the conclusion)" in item["detail"]["en"]
    assert "Fraction d'éjection VG 25,0 % (grade pire que celui de sa ligne dans la conclusion)" in item["detail"]["fr"]


def test_a_row_that_a_note_speaks_of_is_named():
    report = report_of(measured_values(), **MR, **{EF: 30.0})
    assert any(section["notes"] for section in report["sections"])
    assert {"structure": "lv", "key": EF, "reason": "sectionNote"} in pointer(report)["rows"]
    assert "LV ejection fraction 30.0 % (see the note in its section)" in pointer(report)["detail"]["en"]


def test_the_sentence_by_which_readers_know_the_item_stays():
    report = report_of(**MR, **{RVSP: 55.6})
    item = pointer(report)
    assert item["text"] == item["line"] == SENTENCE and item["source"] == "ai" and item["structure"] == "other"
    # The page and the lines for the chat name the rows.
    page = HTMLParser.generate_detection_results({"report": report})
    assert f"<em>{item['detail']['en']}</em>" in page and SENTENCE["en"] not in page
    assert er.conclusion_lines(report, "fr")[-1] == item["detail"]["fr"]
    # Without a finding every highlighted row is meant, and the sentence stays as it is.
    alone = report_of(**{RVSP: 55.6})
    assert alone["conclusion"] == [] and alone["noAbnormalityText"] == SENTENCE


def test_many_rows_are_counted_and_all_are_in_the_list():
    item = pointer(report_of(measured_values(), normal=False))
    assert len(item["rows"]) > 5 and item["detail"]["en"].endswith(f"; +{len(item['rows']) - 5}") and item["detail"]["fr"].endswith(f" ; +{len(item['rows']) - 5}")
    assert len({row["key"] for row in item["rows"]}) == len(item["rows"])


@pytest.mark.parametrize("measured", [None, measured_values()], ids=["AI only", "normal measurements"])
@pytest.mark.parametrize("changed", [{EF: 25.0, "LV systolic function": [0.9, 0.05, 0.05]}, {GLS: 14.0, **MR}, {"normal": False}, {RVSP: 80.0, **MR}, MR])
def test_every_named_row_is_highlighted_or_noted(measured, changed):
    report = report_of(measured, **changed)
    flagged = {row["key"] for section in report["sections"] for row in section["ai"] if row["flagged"]} | {STENOSIS}
    structures = {spec["id"] for spec in CFG["structures"]}
    for item in report["conclusion"]:
        assert ("rows" in item) == ("detail" in item) == (item["concept"] == er.NOT_LISTED)
        for row in item.get("rows", []):
            assert set(row) == {"structure", "key", "reason"} and row["key"] in flagged and row["structure"] in structures
            assert row["reason"] in CFG["strings"]["notListedRows"]["reasons"]


@pytest.mark.parametrize("case", STORED, ids=lambda case: case["name"])
def test_a_report_stored_by_1_3_4_is_drawn_without_names(case):
    result = {**case["result"], "diagnosis": case["result"]["diagnosis"]}
    stored = result["structuredReport"]
    assert stored["thresholdsVersion"] == stored_report.BEFORE_NAMES
    again = stored_report.rebuilt(result, stored, "PanEcho")
    assert again == stored and not any("rows" in item for item in again["conclusion"])
    changed = copy.deepcopy(result)
    changed["structuredReport"]["thresholdsVersion"] = CFG["version"]
    if stored["conclusion"]:
        with pytest.raises(ValueError):
            stored_report.rebuilt(changed, changed["structuredReport"], "PanEcho")


def test_a_named_row_that_was_changed_is_refused():
    result = stored_result(**MR, **{RVSP: 55.6})
    report = json.loads(json.dumps(er.build_report("PanEcho", result, None, None)))
    assert stored_report.rebuilt(result, report, "PanEcho") == report
    for change in ({"rows": []}, {"detail": SENTENCE}):
        damaged = copy.deepcopy(report)
        damaged["conclusion"][-1].update(change)
        with pytest.raises(ValueError):
            stored_report.rebuilt(result, damaged, "PanEcho")
