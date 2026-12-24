"""6.0.8: the total shown is the network's own total on a scale where its screening cut-off is 23."""
from __future__ import annotations

import copy
import json
import math
import random
import re
import sys
from decimal import Decimal
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT), str(ROOT / "tests")]

import render_cases as cases  # noqa: E402
from logic import CustomPredictionService, recalibrated, split_total  # noqa: E402
from report_input import ResultError  # noqa: E402

BEFORE = [case for version in ("6.0.6", "6.0.7") for case in
          json.loads((ROOT / "tests" / "fixtures" / f"reports_{version}.json").read_text(encoding="utf-8"))["cases"]]
POINTS = cases.CLASS_MAPPING["syntax_category"]["score_recalibration"]["points"]
CUT = cases.THRESHOLD


@pytest.fixture
def service(monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "_class_mapping", copy.deepcopy(cases.CLASS_MAPPING), raising=False)
    return CustomPredictionService()


def _stored(service, preds):
    return json.loads(json.dumps({
        "diagnosis": service._diagnosis_text(preds), "predictions": service._format_predictions(preds),
        "modelRecommendations": {**service._recommendations(preds), "presentable": None}}))


def _sweep():
    """0 to 60 by 0.001, and both sides of every place where a call or a rounding changes."""
    values = [i / 1000.0 for i in range(60001)]
    for edge in (0.45, 0.5, 10.0, CUT, 22.95, 23.0, 32.95, 33.0):
        values += [edge, math.nextafter(edge, 0), math.nextafter(edge, 99), edge - 1e-6, edge + 1e-6]
    return sorted(values)


def test_the_anchors():
    assert POINTS == [[10.0, 10.0], [CUT, 23.0], [33.0, 33.0]]  # the middle one is the screening cut-off itself
    for raw, shown in POINTS:
        assert recalibrated(raw, POINTS) == shown
    for same in (0.0, 0.3, 5.0, 9.99, 33.01, 55.5, 140.0):
        assert recalibrated(same, POINTS) == same
    assert recalibrated(18.2, POINTS) == pytest.approx(23.7617, abs=1e-4)


def test_it_never_decreases_and_never_lowers_a_score():
    values = _sweep()
    shown = [recalibrated(x, POINTS) for x in values]
    assert all(a <= b for a, b in zip(shown, shown[1:]))
    assert all(b >= a - 1e-9 for a, b in zip(values, shown))


def test_the_number_the_category_and_the_screen_never_disagree(service):
    last = 0.0
    for raw in _sweep():
        values = service._format_predictions(cases._preds(raw, 7.0, 3.0, cases.SEVERITY[0]))
        shown, positive = values["syntax"]["value"], values["intermediateToHigh"]["positive"]
        assert positive is (raw >= CUT) is (shown >= 23.0) is (values["syntax"]["bandIndex"] >= 2), raw
        assert values["syntax"]["bandIndex"] == sum(shown >= limit for limit in (0.5, 23.0, 33.0)), raw
        assert shown >= last, raw
        last = shown


def test_the_screening_call_is_that_of_6_0_6(service):
    """The territories do not count for it: 6.0.7 also counted their sum."""
    for own, left, right in ((16.0, 12.0, 8.0), (17.5, 0.1, 0.0), (0.0, 30.0, 9.0), (CUT, 1.0, 1.0)):
        preds = cases._preds(own, left, right, cases.SEVERITY[0])
        assert service._format_predictions(preds)["intermediateToHigh"] == \
            service._format_predictions(preds, "own")["intermediateToHigh"]


def test_the_territories_add_up_and_keep_their_proportion(service):
    rng = random.Random(608)
    for _ in range(5000):
        own, left, right = (cases.float32(rng.uniform(0, top)) for top in (60, 40, 25))
        values = service._format_predictions(cases._preds(own, left, right, cases.SEVERITY[0]))
        total, a, b = values["syntax"]["value"], values["territory"]["left"], values["territory"]["right"]
        assert Decimal(str(a)) + Decimal(str(b)) == Decimal(str(total)) and a >= 0 and b >= 0
        assert abs(a - total * left / (left + right)) <= 0.0501


@pytest.mark.parametrize("total, left, right, shown", [
    (28.4, 22.18, 2.63, (25.4, 3.0)), (5.0, 0.0, 2.0, (0.0, 5.0)), (5.0, 2.0, 0.0, (5.0, 0.0)), (0.0, 1.0, 2.0, (0.0, 0.0)),
    (0.6, 0.0, 0.0, (0.0, 0.0))])
def test_split_total(total, left, right, shown):
    assert split_total(total, left, right) == shown


def test_a_total_without_territory_points_is_not_divided(service):
    """The two territory outputs can both be zero while the total is not: nothing says which side it is."""
    stored = _stored(service, cases._preds(0.6, 0.0, 0.0, cases.SEVERITY[0]))
    assert stored["predictions"]["syntax"]["value"] == 0.6
    assert stored["predictions"]["territory"] == {"left": 0.0, "right": 0.0, "unit": "points"}
    english, french = (CustomPredictionService.report_html(stored, lang) for lang in ("en", "fr"))
    assert "no points to either territory" in english and "Total = left + right" not in english
    assert "aucun point à l'un ou l'autre territoire" in french and "Total = gauche + droite" not in french
    assert "left" not in stored["diagnosis"]


def test_every_surface(service):
    stored = _stored(service, cases._preds(18.2, 9.0, 7.5, cases.SEVERITY[0]))
    values = stored["predictions"]
    assert values["syntax"] == {"value": 23.8, "unit": "points", "band": "Intermediate (23-32)", "bandIndex": 2}
    assert values["territory"] == {"left": 13.0, "right": 10.8, "unit": "points"}
    source = values["totalSource"]
    assert source["method"] == "recalibrated total" and source["points"] == POINTS
    assert source["modelHeads"] == {"syntax": 18.2, "syntax_left": 9.0, "syntax_right": 7.5}
    screening = "Screening for a score of 23 or more: positive (model's total 18.2, cut-off 16.98)"
    depistage = "Dépistage d'un score de 23 ou plus : positif (total du modèle : 18,2 ; seuil 16,98)"
    assert stored["diagnosis"] == ("DeepCORO-SYNTAX: modified SYNTAX = 23.8 points (Intermediate (23-32)) | "
                                   f"rescaled total = left 13.0 + right 10.8 | {screening}")
    assert screening in stored["modelRecommendations"]["en"] and depistage in stored["modelRecommendations"]["fr"]
    english, french = (CustomPredictionService.report_html(stored, lang) for lang in ("en", "fr"))
    assert f">{screening}</div>" in english and f">{depistage}</div>" in french
    assert "Total = left + right: 13.0 + 10.8 = 23.8<" in english
    assert "Total = gauche + droite : 13,0 + 10,8 = 23,8<" in french
    assert "Rescaled score: the model's total is unchanged up to 10 and from 33, and its screening cut-off of 16.98 is shown as 23, " \
           "with straight lines between." in english
    assert "Score recalibré : le total du modèle est inchangé jusqu'à 10 et à partir de 33, et son seuil de dépistage de 16,98 est " \
           "affiché comme 23, avec des droites entre ces points." in french
    assert "has not been evaluated" not in english and "n'a pas été évaluée" not in french


def test_the_summary_fits_the_400_characters_the_viewer_shows(service):
    for own in (0.0, 0.3, 9.9, 16.0, 16.979, CUT, 18.0, 22.9, 28.0, 60.0, 140.0):
        for text in service._recommendations(cases._preds(own, 1.0, 0.0, cases.SEVERITY[0])).values():
            assert len(re.sub(r"</?strong>", "", text)) <= 400, text


@pytest.mark.parametrize("head", ["syntax", "syntax_left", "syntax_right"])
@pytest.mark.parametrize("value", [float("nan"), float("inf"), None])
def test_a_missing_or_non_finite_score_gives_no_report(service, head, value):
    preds = {**cases._preds(20.0, 10.0, 5.0, cases.SEVERITY[0]), head: value}
    with pytest.raises(ValueError, match=head):
        service._format_predictions(preds)


@pytest.mark.parametrize("case", BEFORE)
def test_a_result_stored_before_keeps_its_page(service, case):
    """The fixtures were written by the 6.0.6 and the 6.0.7 code."""
    assert CustomPredictionService.report_html(case["result"]) == case["html"]
    assert CustomPredictionService.report_html(case["result"], "fr") == case["htmlFr"]


def test_a_result_is_not_read_as_one_of_another_version(service):
    new = _stored(service, cases._preds(18.2, 9.0, 7.5, cases.SEVERITY[0]))
    as_sum, without, points, head = (copy.deepcopy(new) for _ in range(4))
    as_sum["predictions"]["totalSource"]["method"] = "left + right"
    del without["predictions"]["totalSource"]
    points["predictions"]["totalSource"]["points"][0] = [12.0, 12.0]
    head["predictions"]["totalSource"]["modelHeads"]["syntax"] = 19.2
    for result in (as_sum, without, points, head):
        with pytest.raises(ResultError):
            CustomPredictionService.report_html(result)


def test_the_release_does_not_claim_the_outputs_of_an_earlier_one():
    manifest = json.loads((ROOT / "data" / "model_info.json").read_text(encoding="utf-8"))
    assert manifest["version"] == "6.0.8" and "sameOutputsAs" not in manifest["provenance"]
