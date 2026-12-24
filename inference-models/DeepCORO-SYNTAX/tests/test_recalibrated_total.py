"""6.0.8: the total shown is left + right on a scale where its screening cut-offs for 23 and 33 are 23 and 33."""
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
CUT, HIGH = 16.18, 26.38  # on left + right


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
    for edge in (0.45, 0.5, 10.0, CUT, 22.95, 23.0, HIGH, 32.95, 33.0, 40.0):
        values += [edge, math.nextafter(edge, 0), math.nextafter(edge, 99), edge - 1e-6, edge + 1e-6]
    return sorted(values)


def test_the_anchors():
    assert POINTS == [[10.0, 10.0], [CUT, 23.0], [HIGH, 33.0], [40.0, 40.0]]
    for raw, shown in POINTS:
        assert recalibrated(raw, POINTS) == shown
    for same in (0.0, 0.3, 5.0, 9.99, 40.01, 55.5, 140.0):
        assert recalibrated(same, POINTS) == same
    assert recalibrated(18.0, POINTS) == pytest.approx(24.7843, abs=1e-4)
    assert recalibrated(30.0, POINTS) == pytest.approx(34.8605, abs=1e-4)


def test_it_never_decreases_and_never_lowers_a_score():
    values = _sweep()
    shown = [recalibrated(x, POINTS) for x in values]
    assert all(a <= b for a, b in zip(shown, shown[1:]))
    assert all(b >= a - 1e-9 for a, b in zip(values, shown))


def test_the_number_the_category_and_the_screen_never_disagree(service):
    last = 0.0
    for raw in _sweep():
        values = service._format_predictions(cases._preds(60.0 - raw, raw, 0.0, cases.SEVERITY[0]))
        shown, positive = values["syntax"]["value"], values["intermediateToHigh"]["positive"]
        assert positive is (raw >= CUT) is (shown >= 23.0) is (values["syntax"]["bandIndex"] >= 2), raw
        assert values["syntax"]["bandIndex"] == sum(shown >= limit for limit in (0.5, 23.0, 33.0)), raw
        assert (raw >= HIGH) is (values["syntax"]["bandIndex"] == 3), raw
        assert Decimal(str(values["territory"]["left"])) + Decimal(str(values["territory"]["right"])) == Decimal(str(shown))
        assert shown >= last, raw
        last = shown


@pytest.mark.parametrize("raw, shown, index", [
    (0.0, 0.0, 0), (16.13, 22.9, 1), (16.17, 22.9, 1),  # 16.17 rescales to 22.98: neither "23.0" nor positive
    (16.18, 23.0, 2), (26.3, 32.9, 2), (26.37, 32.9, 2), (26.38, 33.0, 3)])
def test_band_and_screen_are_read_from_the_number_shown(service, raw, shown, index):
    stored = _stored(service, cases._preds(50.0, raw * 0.75, raw * 0.25, cases.SEVERITY[0]))
    band = ("Zero", "Low (1-22)", "Intermediate (23-32)", "High (>=33)")[index]
    assert stored["predictions"]["syntax"] == {"value": shown, "unit": "points", "band": band, "bandIndex": index}
    assert stored["predictions"]["intermediateToHigh"]["positive"] is (shown >= 23.0)
    assert f"= {shown} points ({band})" in stored["diagnosis"]
    call, appel = ("positive", "positif") if shown >= 23.0 else ("negative", "négatif")
    english, french = (CustomPredictionService.report_html(stored, lang) for lang in ("en", "fr"))
    assert f'<div class="val">{shown}</div>' in english and f'<span class="badge">{band}</span>' in english
    assert f"Screening for a score of 23 or more: {call} (" in english and f"23 ou plus : {appel} (" in french
    assert f'<span class="badge">{service.BAND_FR[index]}</span>' in french


def test_the_separate_total_of_the_network_decides_nothing(service):
    """It is kept in totalSource only. Up to 6.0.6 it was the total shown, and in 6.0.7 it could decide the screen alone."""
    seen = []
    for own in (0.0, 16.0, 30.0, 99.0):
        preds = cases._preds(own, 9.0, 7.0, cases.SEVERITY[0])
        values = service._format_predictions(preds)
        assert values["totalSource"].pop("modelHeads")["syntax"] == own
        seen.append((values, service._diagnosis_text(preds), service._recommendations(preds)))
    assert seen[0][0]["intermediateToHigh"]["positive"] is False and all(item == seen[0] for item in seen)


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
    (0.0, 0.0, 0.0, (0.0, 0.0))])
def test_split_total(total, left, right, shown):
    assert split_total(total, left, right) == shown


def test_every_surface(service):
    stored = _stored(service, cases._preds(19.0, 10.0, 8.0, cases.SEVERITY[0]))
    values = stored["predictions"]
    assert values["syntax"] == {"value": 24.8, "unit": "points", "band": "Intermediate (23-32)", "bandIndex": 2}
    assert values["territory"] == {"left": 13.8, "right": 11.0, "unit": "points"}
    assert values["intermediateToHigh"]["positive"] is True and values["intermediateToHigh"]["threshold"] == CUT
    source = values["totalSource"]
    assert source["method"] == "recalibrated left + right" and source["points"] == POINTS and source["rawSum"] == 18.0
    assert source["modelHeads"] == {"syntax": 19.0, "syntax_left": 10.0, "syntax_right": 8.0}
    screening = "Screening for a score of 23 or more: positive (left + right before rescaling 18.0, cut-off 16.18)"
    depistage = "Dépistage d'un score de 23 ou plus : positif (gauche + droite avant recalibrage : 18,0 ; seuil 16,18)"
    assert stored["diagnosis"] == ("DeepCORO-SYNTAX: modified SYNTAX = 24.8 points (Intermediate (23-32)) | "
                                   f"rescaled total = left 13.8 + right 11.0 | {screening}")
    assert screening in stored["modelRecommendations"]["en"] and depistage in stored["modelRecommendations"]["fr"]
    english, french = (CustomPredictionService.report_html(stored, lang) for lang in ("en", "fr"))
    assert f">{screening}</div>" in english and f">{depistage}</div>" in french
    assert "Total = left + right: 13.8 + 11.0 = 24.8<" in english
    assert "Total = gauche + droite : 13,8 + 11,0 = 24,8<" in french
    assert "Score rescaled so that the screening cut-offs for 23 and 33 (16.18 and 26.38) fall on 23 and 33" in english
    assert "Score recalibré pour que les seuils de dépistage de 23 et de 33 (16,18 et 26,38) tombent sur 23 et 33" in french
    assert "has not been evaluated" not in english and "n'a pas été évaluée" not in french


def test_the_summary_fits_the_400_characters_the_viewer_shows(service):
    for total in (0.0, 0.3, 9.9, 16.0, 16.179, CUT, 18.0, 22.9, HIGH, 28.0, 60.0, 140.0):
        for text in service._recommendations(cases._preds(1.0, total, 0.0, cases.SEVERITY[0])).values():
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
    head["predictions"]["totalSource"]["modelHeads"]["syntax_left"] = 9.5
    for result in (as_sum, without, points, head):
        with pytest.raises(ResultError):
            CustomPredictionService.report_html(result)


def test_the_release_does_not_claim_the_outputs_of_an_earlier_one():
    manifest = json.loads((ROOT / "data" / "model_info.json").read_text(encoding="utf-8"))
    assert manifest["version"] == "6.0.8" and "sameOutputsAs" not in manifest["provenance"]
