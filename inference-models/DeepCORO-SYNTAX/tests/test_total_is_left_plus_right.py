"""The total shown is left + right (6.0.7), and results stored before keep their page."""
from __future__ import annotations

import copy
import json
import random
import re
import sys
from decimal import Decimal
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT), str(ROOT / "tests")]

import render_cases as cases  # noqa: E402
from logic import CustomPredictionService  # noqa: E402
from report_input import ResultError  # noqa: E402

BEFORE = json.loads((ROOT / "tests" / "fixtures" / "reports_6.0.6.json").read_text(encoding="utf-8"))["cases"]


@pytest.fixture
def service(monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "_class_mapping", copy.deepcopy(cases.CLASS_MAPPING), raising=False)
    return CustomPredictionService()


def _stored(service, preds):
    return json.loads(json.dumps({
        "diagnosis": service._diagnosis_text(preds), "predictions": service._format_predictions(preds),
        "modelRecommendations": {**service._recommendations(preds), "presentable": None}}))


def _printed(html):
    """Total, left and right as the page prints them."""
    values = re.findall(r'<div class="(?:val|v)">([^<]*)</div>', html)
    assert len(values) == 3
    return [Decimal(value.replace(",", ".")) for value in values]


def test_the_reported_case_adds_up(service):
    preds = cases._preds(2.8, 1.4, 0.9, cases.SEVERITY[1])
    stored = _stored(service, preds)
    assert stored["predictions"]["syntax"] == {"value": 2.3, "unit": "points", "band": "Low (1-22)", "bandIndex": 1}
    assert stored["predictions"]["territory"] == {"left": 1.4, "right": 0.9, "unit": "points"}
    source = stored["predictions"]["totalSource"]
    assert source["method"] == "left + right"
    assert source["modelHeads"] == {"syntax": 2.8, "syntax_left": 1.4, "syntax_right": 0.9}
    assert stored["diagnosis"].endswith("total = left 1.4 + right 0.9")
    assert "= left + right = 2.3 points" in stored["modelRecommendations"]["en"]
    assert "= gauche + droite = 2.3 points" in stored["modelRecommendations"]["fr"]
    english, french = (CustomPredictionService.report_html(stored, lang) for lang in ("en", "fr"))
    assert "Total = left + right: 1.4 + 0.9 = 2.3<" in english
    assert "Total = gauche + droite : 1,4 + 0,9 = 2,3<" in french
    assert "2.8" not in english and "2,8" not in french


def test_the_printed_numbers_add_up_and_the_sum_is_rounded_once(service):
    rng = random.Random(607)
    pairs = [(1.44, 0.94), (1.46, 0.96), (0.04, 0.04), (0.05, 0.05), (0.0, 0.04), (12.25, 10.75), (0.0, 0.0)]
    pairs += [(cases.float32(rng.uniform(0, 40)), cases.float32(rng.uniform(0, 25))) for _ in range(5000)]
    for left, right in pairs:
        preds = cases._preds(rng.uniform(0, 60), left, right, cases.SEVERITY[0])
        for lang in (None, "fr"):
            total, a, b = _printed(service._render_html(preds, service._recommendations(preds), lang))
            assert total == a + b and total == Decimal(str(round(left + right, 1))), (left, right)
            assert a >= 0 and b >= 0 and abs(float(a) - left) <= 0.1001 and abs(float(b) - right) <= 0.1001
        values = service._format_predictions(preds)
        assert Decimal(str(values["syntax"]["value"])) == \
            Decimal(str(values["territory"]["left"])) + Decimal(str(values["territory"]["right"]))


def test_the_category_is_that_of_the_sum(service):
    for own, left, right, band in ((40.0, 0.2, 0.1, "Zero"), (40.0, 20.0, 2.0, "Low (1-22)"),
                                   (5.0, 20.0, 4.0, "Intermediate (23-32)"), (5.0, 25.0, 9.0, "High (>=33)")):
        preds = cases._preds(own, left, right, cases.SEVERITY[0])
        assert service._format_predictions(preds)["syntax"]["band"] == band
        assert f'<span class="badge">{band}</span>' in service._render_html(preds, service._recommendations(preds))


# raw left, raw right (raw sum), total shown, category
# 22.95 is just below its half-tenth in binary, 32.95 just above.
CUTS = [(20.0, 2.94, 22.9, 1), (20.0, 2.95, 22.9, 1), (20.0, 2.951, 23.0, 2), (20.0, 2.96, 23.0, 2), (20.0, 2.999, 23.0, 2),
        (20.0, 3.0, 23.0, 2), (20.0, 2.6, 22.6, 1), (30.0, 2.94, 32.9, 2), (30.0, 2.95, 33.0, 3), (30.0, 2.96, 33.0, 3), (30.0, 3.0, 33.0, 3),
        (0.3, 0.14, 0.4, 0), (0.3, 0.16, 0.5, 1)]


@pytest.mark.parametrize("left, right, total, index", CUTS)
def test_the_category_is_that_of_the_total_shown(service, left, right, total, index):
    """Every place that names a category names the one of the number printed beside it."""
    stored = _stored(service, cases._preds(5.0, left, right, cases.SEVERITY[0]))
    band = ("Zero", "Low (1-22)", "Intermediate (23-32)", "High (>=33)")[index]
    assert stored["predictions"]["syntax"] == {"value": total, "unit": "points", "band": band, "bandIndex": index}
    assert f"= {total} points ({band})" in stored["diagnosis"]
    for lang in ("en", "fr"):
        assert f"= {total} points ({band}).</strong>" in stored["modelRecommendations"][lang]
    assert f"In the {service.CATEGORY_EN[index]} category." in stored["modelRecommendations"]["en"]
    assert f"Dans la catégorie {service.CATEGORY_FR[index]}." in stored["modelRecommendations"]["fr"]
    english, french = (CustomPredictionService.report_html(stored, lang) for lang in ("en", "fr"))
    assert f'<span class="badge">{band}</span>' in english and f'<div class="val">{total}</div>' in english
    assert f'<span class="badge">{service.BAND_FR[index]}</span>' in french
    assert _printed(french)[0] == Decimal(str(total))


def test_the_total_and_its_category_never_disagree(service):
    """Sums on both sides of each half-tenth around the cuts."""
    for cut in (0.5, 16.98, 23.0, 33.0):
        for step in range(-200, 201):
            right = cut + step / 1000.0 - cut / 2
            values = service._format_predictions(cases._preds(0.0, cut / 2, right, cases.SEVERITY[0]))
            shown = values["syntax"]["value"]
            assert values["syntax"]["bandIndex"] == sum(shown >= limit for limit in (0.5, 23.0, 33.0)), (cut, step)
            assert values["intermediateToHigh"]["positive"] is (cut / 2 + right >= cases.THRESHOLD), (cut, step)


@pytest.mark.parametrize("head", ["syntax", "syntax_left", "syntax_right"])
@pytest.mark.parametrize("value", [float("nan"), float("inf"), None])
def test_a_missing_or_non_finite_score_gives_no_report(service, head, value):
    """A side without a score must not count as 0: the total would be one side. NaN used to read "High (>=33)"."""
    preds = cases._preds(20.0, 10.0, 5.0, cases.SEVERITY[0])
    if value is None:
        del preds[head]
    else:
        preds[head] = value
    recommendations = service._recommendations(cases._preds(20.0, 10.0, 5.0, cases.SEVERITY[0]))
    for write in (service._format_predictions, service._diagnosis_text, service._recommendations,
                  lambda p: service._render_html(p, recommendations)):
        with pytest.raises(ValueError, match=head):
            write(preds)


def test_negative_heads_count_as_zero(service):
    import torch
    preds = service._postprocess({"syntax": torch.tensor([[-2.0]]), "syntax_left": torch.tensor([[-1.5]]),
                                  "syntax_right": torch.tensor([[7.5]])})
    values = service._format_predictions(preds)
    assert values["syntax"]["value"] == 7.5 and values["territory"] == {"left": 0.0, "right": 7.5, "unit": "points"}


def test_the_page_says_that_a_side_may_not_have_been_filmed(service):
    """The network gives both scores whatever was filmed, and the service does not know which arteries were."""
    stored = _stored(service, cases._preds(2.8, 1.4, 0.9, cases.SEVERITY[1]))
    assert "does not check that both coronary arteries were filmed" in CustomPredictionService.report_html(stored)
    assert "ne vérifie pas que les deux artères coronaires ont été filmées" in \
        CustomPredictionService.report_html(stored, "fr")


def test_screening_counts_the_separate_total_and_the_sum(service):
    """The threshold was selected on the separate total: a positive one is never lost. And the page never says "below"
    for a sum of 23 or more."""
    for own, left, positive, separate in ((20.0, 10.0, True, True), (10.0, 25.0, True, False), (20.0, 20.0, True, False),
                                          (20.0, 16.96, True, True), (10.0, 16.96, False, False),
                                          (10.0, 10.0, False, False)):
        preds = cases._preds(own, left, 0.0, cases.SEVERITY[0])
        recommendations = service._recommendations(preds)
        assert service._format_predictions(preds)["intermediateToHigh"]["positive"] is positive
        assert ("Heart Team" in recommendations["en"], "rule-out" in recommendations["en"]) == (positive, not positive)
        for lang, words in (("en", "on the model's separate total"), ("fr", "sur le total distinct du modèle")):
            assert (words in service._render_html(preds, recommendations, lang)) is separate


def test_the_summary_fits_the_400_characters_the_viewer_shows(service):
    for left in (0.0, 9.9, 16.0, 18.0, 28.0, 60.0):
        for text in service._recommendations(cases._preds(0.0, left, 0.0, cases.SEVERITY[0])).values():
            assert len(re.sub(r"</?strong>", "", text)) <= 400


@pytest.mark.parametrize("case", BEFORE)
def test_a_result_stored_before_keeps_its_page(service, case):
    """The fixture was written by the 6.0.6 code."""
    assert CustomPredictionService.report_html(case["result"]) == case["html"]
    assert CustomPredictionService.report_html(case["result"], "fr") == case["htmlFr"]


def test_a_result_is_not_read_as_one_of_another_version(service):
    new = _stored(service, cases._preds(2.8, 1.4, 0.9, cases.SEVERITY[1]))
    without = copy.deepcopy(new)
    del without["predictions"]["totalSource"]
    old = copy.deepcopy(BEFORE[0]["result"])
    old["predictions"]["totalSource"] = new["predictions"]["totalSource"]
    other = copy.deepcopy(new)
    other["predictions"]["totalSource"]["modelHeads"]["syntax_left"] = 5.0
    for result in (without, old, other):
        with pytest.raises(ResultError):
            CustomPredictionService.report_html(result)


def test_the_release_does_not_claim_the_outputs_of_an_earlier_one():
    manifest = json.loads((ROOT / "data" / "model_info.json").read_text(encoding="utf-8"))
    assert manifest["version"] == "6.0.7" and "sameOutputsAs" not in manifest["provenance"]
