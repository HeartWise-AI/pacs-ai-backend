"""The conclusion does not hide a highlighted row (1.3.4), an estimate that no patient can have is not read, and
/inference/render-report draws the stored results of 1.3.3 and later. Invented values only, no patient data."""

import asyncio
import base64
import copy
import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

from invented_result import CFG, stored_result  # noqa: E402
from report_mutations import AI_MAX, measured_values  # noqa: E402
from utils import echo_report as er  # noqa: E402
from utils.html_parser import HTMLParser  # noqa: E402

STORED_1_3_3 = json.loads((ROOT / "tests/fixtures/stored_reports_1.3.3.json").read_text(encoding="utf-8"))
NOT_LISTED = CFG["strings"]["abnormalNotRetained"]
MR = {"Mitral valve regurgitation": [0.05, 0.9, 0.05]}
ROOT_CM = "Transverse aortic root diameter"
# Highlighted, and no finding: a class of PanEcho, the pressure band, a normal class that the abnormal ones outweigh.
ROWS = {"Global longitudinal strain": 14.0, "RV systolic excursion velocity (RV S')": 7.0,
        "Right ventricular (RV) systolic pressure": 55.6, "RV size": [0.306, 0.223, 0.471]}


def report_of(measured=None, **changed):
    return er.build_report("PanEcho", stored_result(**changed), measured, None)


def last_line(report):
    return report["conclusion"][-1]["line"] if report["conclusion"] else None


@pytest.mark.parametrize("key", ROWS)
def test_the_conclusion_ends_with_the_sentence_when_a_highlighted_row_has_no_line(key):
    report = report_of(**MR, **{key: ROWS[key]})
    assert [item["concept"] for item in report["conclusion"]] == ["mr", er.NOT_LISTED]
    assert last_line(report) == report["conclusion"][-1]["text"] == NOT_LISTED
    assert report["noAbnormality"] is False and report["noAbnormalityText"] is None
    page = HTMLParser.generate_detection_results({"report": report, "modelLabel": "PanEcho"})
    assert all(text in page for text in NOT_LISTED.values())


def test_a_note_without_a_line_gives_the_sentence_too():
    report = report_of(measured_values(), **MR, **{"Left ventricular (LV) ejection fraction": 30.0})
    assert any(section["notes"] for section in report["sections"]) and last_line(report) == NOT_LISTED


def test_a_highlighted_row_alone_keeps_the_sentence_where_it_was():
    report = report_of(**{"Global longitudinal strain": 14.0})
    assert report["conclusion"] == [] and report["noAbnormality"] is False and report["noAbnormalityText"] == NOT_LISTED


@pytest.mark.parametrize("changed", [{}, MR, {"Left ventricular (LV) ejection fraction": 30.0}])
def test_the_sentence_is_not_said_when_every_highlighted_row_has_a_line(changed):
    assert er.NOT_LISTED not in [item["concept"] for item in report_of(**changed)["conclusion"]]


@pytest.mark.parametrize("value", [8.1, 20.0])
def test_an_aortic_root_that_no_patient_can_have_is_not_a_finding(value):
    for more in ({}, MR):
        report = report_of(**more, **{ROOT_CM: value})
        assert [(item["source"], item["quantity"], item["value"]) for item in report["impossibleValues"]] == [("ai", "aorticRoot", value)]
        assert report["noAbnormality"] is False and "aorticRoot" not in [item["concept"] for item in report["conclusion"]]
        assert ROOT_CM not in json.dumps([row for section in report["sections"] for row in section["ai"]])
        assert "impossible value left out" in (report["noAbnormalityText"] or report["incompleteText"])["en"]


def test_every_estimate_has_a_highest_value():
    quantities = CFG["plausibleRanges"]["quantities"]
    assert {key: most for key, most in CFG["plausibleRanges"]["aiMax"].items() if key != "comment"} == AI_MAX
    assert all(quantities[key]["max"] > most for key, most in AI_MAX.items())
    for family in CFG["plausibleRanges"]["ai"].values():
        for quantity in family.values():
            most = min(AI_MAX.get(quantity, 1e9), quantities[quantity]["max"])
            limit = {"cm": 12, "m/s": 8, "mmHg": 256 if quantity == "avPeakGradient" else 200, "%": 100}.get(quantities[quantity]["unit"])
            assert limit is None or most <= limit, quantity


# ------------------------------------------------------------------------------------------- render-report


def _post(body, query=b""):
    import main
    sent = []

    async def receive():
        return {"type": "http.request", "body": body if isinstance(body, bytes) else json.dumps(body).encode(), "more_body": False}

    async def send(message):
        sent.append(message)

    scope = {"type": "http", "asgi": {"version": "3.0"}, "http_version": "1.1", "method": "POST", "scheme": "http", "path": "/inference/render-report",
             "raw_path": b"/inference/render-report", "root_path": "", "query_string": query, "headers": [(b"content-type", b"application/json")],
             "client": ("test", 1), "server": ("test", 80), "state": {}}
    asyncio.run(main.app(scope, receive, send))
    answer = json.loads(b"".join(message.get("body", b"") for message in sent))
    page = (answer.get("data") or {}).get("htmlBase64")
    return sent[0]["status"], base64.b64decode(page).decode("utf-8") if page else answer.get("message")


def as_stored(measured=None, **changed):
    result = stored_result(**changed)
    report = er.build_report("PanEcho", result, measured, None)
    return json.loads(json.dumps({**result, "diagnosis": json.dumps(result["diagnosis"]), "structuredReport": report, "reportNotAssessed": None}))


def test_the_gateway_is_told_that_the_model_draws_its_report():
    info = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))
    assert info["capabilities"] == {"renderReport": True}


@pytest.mark.parametrize("measured", [None, measured_values()], ids=["no SR", "SR"])
@pytest.mark.parametrize("changed", [{}, {**MR, **ROWS}, {ROOT_CM: 20.0}], ids=["normal", "highlighted", "impossible"])
def test_a_stored_result_is_drawn_as_the_page_of_its_prediction(changed, measured):
    result = as_stored(measured, **changed)
    assert _post({"result": result}, b"language=fr") == (
        200, HTMLParser.generate_detection_results({"report": result["structuredReport"], "modelLabel": "PanEcho"}))


@pytest.mark.parametrize("case", STORED_1_3_3, ids=lambda case: case["name"])
def test_a_result_stored_by_1_3_3_is_drawn_as_it_was(case):
    status, page = _post({"result": case["result"]})
    assert status == 200
    if case["name"] == "an aortic root of 9 cm":
        assert "aneurysm" in case["page"] and "aneurysm" not in page and "impossible value left out: Aortic root 9 cm" in page
    else:
        assert page == case["page"]


def test_a_result_that_is_damaged_or_older_is_refused():
    good = as_stored(**MR)
    damaged = copy.deepcopy(good)
    damaged["structuredReport"]["conclusion"].pop()
    other = copy.deepcopy(good)
    other["predictions"]["Global longitudinal strain"] = 3.0
    older = copy.deepcopy(good)
    older["structuredReport"]["thresholdsVersion"] = "2026-12-25.1"
    for result in (damaged, other, older, {**good, "structuredReport": None}, {"diagnosis": "{}", "predictions": {}}, None):
        assert _post({"result": result})[0] == 422
    assert _post(b"{")[0] == 422 and _post(b" " * (4 * 2**20 + 1))[0] == 413


def test_a_result_without_a_report_says_that_nothing_was_assessed():
    result = {**as_stored(), "structuredReport": None}
    result["reportNotAssessed"] = json.loads(json.dumps(er.not_assessed("PanEcho", result, None)))
    status, page = _post({"result": result})
    assert status == 200 and er.NOT_ASSESSED["en"] in page and "No significant" not in page
