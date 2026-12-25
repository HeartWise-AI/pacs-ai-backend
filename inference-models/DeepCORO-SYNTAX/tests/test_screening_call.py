"""6.2.0: the screening call decides, and the number shown is left + right scaled so that it always agrees with the call."""
from __future__ import annotations

import base64
import copy
import csv
import json
import math
import os
import random
import re
import sys
from decimal import Decimal
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT), str(ROOT / "tests")]

import render_cases as cases  # noqa: E402
from logic import CustomPredictionService, scaled, scores_shown  # noqa: E402
from report_input import ResultError  # noqa: E402
from utils.http_utils import JsonPredictionResponse  # noqa: E402

BEFORE = {version: json.loads((ROOT / "tests" / "fixtures" / f"reports_{version}.json").read_text(encoding="utf-8"))["cases"]
          for version in ("6.0.6", "6.0.7", "6.1.0")}
CUT, HIGH = 16.18, 26.38  # on the model's left + right
CUTOFFS = {"intermediate_or_higher": CUT, "high": HIGH}
CALLS = ("negative", "intermediate_or_higher", "high")
CATEGORIES = ("Zero", "Low (1-22)", "Intermediate (23-32)", "High (>=33)")
BANDS = ("Zero", "Low (under 23)", "Intermediate (23–32), flagged by the model, to verify",
         "High (33 or more), flagged by the model, to verify")
BANDS_FR = ("Nul", "Faible (moins de 23)", "Intermédiaire (23 à 32), signalé par le modèle, à vérifier",
            "Élevé (33 ou plus), signalé par le modèle, à vérifier")
COLOURS = ("#27ae60", "#27ae60", "#e67e22", "#c0392b")


@pytest.fixture
def service(monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "_class_mapping", copy.deepcopy(cases.CLASS_MAPPING), raising=False)
    return CustomPredictionService()


def _stored(service, left, right=0.0, own=50.0):
    preds = cases._preds(own, left, right, cases.SEVERITY[0])
    return json.loads(json.dumps({
        "diagnosis": service._diagnosis_text(preds), "predictions": service._format_predictions(preds),
        "modelRecommendations": {**service._recommendations(preds), "presentable": None}}))


def _pages(stored):
    return [CustomPredictionService.report_html(stored, lang) for lang in ("en", "fr")]


# -- the scale ------------------------------------------------------------------------------------------------------

def _sums():
    values = [i / 100.0 for i in range(20001)] + [250.0, 999.9, 2000.0]
    for edge in (0.3, 0.5, 16.1, CUT, 20.0, HIGH, 33.0):
        values += [edge, math.nextafter(edge, 0), math.nextafter(edge, 99), edge - 1e-9, edge + 1e-9, edge - 0.005, edge + 0.005]
    rng = random.Random(620)
    return sorted(values + [cases.float32(rng.uniform(0, 70)) for _ in range(20000)])


@pytest.mark.parametrize("total, shown", [(0.0, 0.0), (8.09, 11.5), (CUT, 23.0), (21.28, 28.0), (HIGH, 33.0), (36.38, 43.0),
                                          (993.38, 1000.0)])
def test_the_scale_has_the_agreed_points(total, shown):
    assert scaled(total, CUTOFFS) == pytest.approx(shown, abs=1e-9)
    assert scaled(CUT, CUTOFFS) == 23.0 and scaled(HIGH, CUTOFFS) == 33.0  # exactly


def test_the_scale_rises_strictly_and_never_lowers_a_value():
    sums = _sums()
    for low, high in zip(sums, sums[1:]):
        a, b = scaled(low, CUTOFFS), scaled(high, CUTOFFS)
        assert a < b if high - low > 1e-12 else a <= b, (low, high)
    assert all(scaled(total, CUTOFFS) >= total for total in sums)


def test_the_number_the_band_and_the_call_never_contradict_each_other(service):
    last = 0.0
    for total in _sums():
        values = service._format_predictions(cases._preds(5.0, total, 0.0, cases.SEVERITY[0]))
        syntax, call = values["syntax"], values["screening"]["call"]
        shown, printed = syntax["value"], Decimal(f"{syntax['value']:.1f}")
        assert Decimal(str(shown)) == printed  # one decimal
        assert call == CALLS[(total >= CUT) + (total >= HIGH)], total
        assert (call == "negative") == (printed < 23), total
        assert (call == "intermediate_or_higher") == (23 <= printed < 33), total
        assert (call == "high") == (printed >= 33), total
        assert values["intermediateToHigh"]["positive"] is (printed >= 23)
        index = sum(printed >= limit for limit in (Decimal("0.5"), 23, 33))
        assert (syntax["bandIndex"], syntax["numberCategoryIndex"]) == (index, index)
        assert (syntax["band"], syntax["numberCategory"]) == (BANDS[index], CATEGORIES[index])
        assert shown >= last and shown >= round(total, 1)  # the order is kept, and no number is below the model's own
        assert abs(shown - scaled(total, CUTOFFS)) < 0.1001
        assert syntax["modelSum"] == total
        last = shown


def test_the_printed_sides_add_up_to_the_printed_total(service):
    rng = random.Random(621)
    pairs = [(0.0, 0.0), (0.0, 9.0), (9.0, 0.0), (0.01, 0.01), (16.17, 0.0), (0.0, 16.1799), (8.09, 8.09), (13.19, 13.19), (500.0, 500.0)]
    pairs += [(cases.float32(rng.uniform(0, 40)), cases.float32(rng.uniform(0, 25))) for _ in range(20000)]
    for left, right in pairs:
        values = service._format_predictions(cases._preds(5.0, left, right, cases.SEVERITY[0]))
        side = values["territory"]
        a, b = Decimal(str(side["left"])), Decimal(str(side["right"]))
        assert a + b == Decimal(str(values["syntax"]["value"])) and a >= 0 and b >= 0, (left, right)
        assert a.as_tuple().exponent == b.as_tuple().exponent == -1
        assert (side["modelLeft"], side["modelRight"]) == (left, right)
        if left + right:  # in the proportion of the model's sides
            assert abs(float(a) - values["syntax"]["value"] * left / (left + right)) <= 0.0501
    assert scores_shown(6.0, 0.0, CUTOFFS) == (8.5, 8.5, 0.0)


# -- what every surface says ----------------------------------------------------------------------------------------

# left, right of the model, index of the band, sentence in English and in French
CASES = [
    (0.0, 0.0, 0, "SYNTAX score under 23. Estimated score: 0.", "Score SYNTAX inférieur à 23. Score estimé : 0."),
    (0.2, 0.1, 0, "SYNTAX score under 23. Estimated score: 0.4 (left 0.3 + right 0.1).",
     "Score SYNTAX inférieur à 23. Score estimé : 0,4 (gauche 0,3 + droite 0,1)."),
    (0.36, 0.0, 1, "SYNTAX score under 23. Estimated score: 0.5 (left 0.5 + right 0.0).",
     "Score SYNTAX inférieur à 23. Score estimé : 0,5 (gauche 0,5 + droite 0,0)."),
    (9.0, 3.0, 1, "SYNTAX score under 23. Estimated score: 17.1 (left 12.8 + right 4.3).",
     "Score SYNTAX inférieur à 23. Score estimé : 17,1 (gauche 12,8 + droite 4,3)."),
    (12.0, 4.17, 1, "SYNTAX score under 23. Estimated score: 22.9 (left 17.0 + right 5.9).",
     "Score SYNTAX inférieur à 23. Score estimé : 22,9 (gauche 17,0 + droite 5,9)."),
    (12.0, 4.18, 2, "SYNTAX score 23 or more (flagged by the model, to verify). Estimated score: 23.0 (left 17.1 + right 5.9).",
     "Score SYNTAX de 23 ou plus (signalé par le modèle, à vérifier). Score estimé : 23,0 (gauche 17,1 + droite 5,9)."),
    (12.0, 4.185, 2, "SYNTAX score 23 or more (flagged by the model, to verify). Estimated score: 23.0 (left 17.1 + right 5.9).",
     "Score SYNTAX de 23 ou plus (signalé par le modèle, à vérifier). Score estimé : 23,0 (gauche 17,1 + droite 5,9)."),
    (15.0, 11.37, 2, "SYNTAX score 23 or more (flagged by the model, to verify). Estimated score: 32.9 (left 18.7 + right 14.2).",
     "Score SYNTAX de 23 ou plus (signalé par le modèle, à vérifier). Score estimé : 32,9 (gauche 18,7 + droite 14,2)."),
    (15.0, 11.38, 3, "SYNTAX score 33 or more (flagged by the model, to verify). Estimated score: 33.0 (left 18.8 + right 14.2).",
     "Score SYNTAX de 33 ou plus (signalé par le modèle, à vérifier). Score estimé : 33,0 (gauche 18,8 + droite 14,2)."),
    (40.0, 20.0, 3, "SYNTAX score 33 or more (flagged by the model, to verify). Estimated score: 66.6 (left 44.4 + right 22.2).",
     "Score SYNTAX de 33 ou plus (signalé par le modèle, à vérifier). Score estimé : 66,6 (gauche 44,4 + droite 22,2)."),
]
RULE_OUT = (
    "The model's value here is rule-out: negative predictive value was 0.99 and 0.97 in the two held-out cohorts. Confirm "
    "against the images; a result just under 23 deserves a closer look.",
    "Utile pour l'exclusion : valeur prédictive négative de 0,99 et 0,97 dans les deux cohortes de test. Confirmer sur les "
    "images ; un résultat juste sous 23 mérite un examen attentif.")
CONFIRM = ("Confirm against the images before any decision; if confirmed, refer to the Heart Team.",
           "Confirmer sur les images avant toute décision ; si confirmé, référer à l'équipe cardiaque.")
ERROR_RATES = (
    ("On the test set, 6 of 400 results under 23 had a reference score of 23 or more.", None),
    ("On the test set, 7 of 10 results from 23 to 32 had a reference score below 23.",
     "Dans le test, parmi les résultats de 23 à 32, 7 sur 10 avaient une référence sous 23."),
    ("On the test set, half of the results of 33 or more had a reference score below 33.",
     "Dans le test, parmi les résultats de 33 ou plus, la moitié avaient une référence sous 33."),
)


@pytest.mark.parametrize("left, right, index, english, french", CASES)
def test_every_surface_gives_the_class_then_the_score(service, left, right, index, english, french):
    stored = _stored(service, left, right)
    values, rate = stored["predictions"], ERROR_RATES[max(0, index - 1)]
    assert values["syntax"]["band"] == BANDS[index]
    assert stored["diagnosis"] == f"DeepCORO-SYNTAX (modified SYNTAX score): {english} {rate[0]}"
    endings = RULE_OUT if index < 2 else tuple(f"{share} {confirm}" for share, confirm in zip(rate, CONFIRM))
    recommendations = stored["modelRecommendations"]
    assert recommendations["en"] == f"<strong>{english}</strong> {endings[0]}"
    assert recommendations["fr"] == f"<strong>{french}</strong> {endings[1]}"
    shown = f"{values['syntax']['value']:.1f}"
    for page, number, band, text in zip(_pages(stored), (shown, shown.replace(".", ",")), (BANDS[max(1, index)], BANDS_FR[max(1, index)]),
                                        (recommendations["en"], recommendations["fr"])):
        assert f'<div class="val">{number}</div>' in page and f'<span class="badge">{band}</span>' in page
        assert f"background:{COLOURS[index]};}}" in page
        assert page.index(text) < page.index('<div class="val">')  # the class comes first


@pytest.mark.parametrize("case", CASES)
def test_the_scale_of_the_model_stays_out_of_the_sentences(service, case):
    stored = _stored(service, *case[:2])
    for text in (stored["diagnosis"], stored["modelRecommendations"]["en"], stored["modelRecommendations"]["fr"]):
        for number in ("16.18", "16,18", "26.38", "26,38"):
            assert number not in text
    for page in _pages(stored):  # only in the method note
        before = page.split('<div class="sum"')[0]
        assert not re.search(r"16[.,]18|26[.,]38", before) and re.search(r"(on the model's own sum:|sur la somme propre du modèle :) 16[.,]18 (and|et) 26[.,]38", page)
        assert len(re.findall(r"16[.,]18", page)) == len(re.findall(r"26[.,]38", page)) == 1


def test_the_stored_fields(service):
    values = _stored(service, 12.8, 4.4, 19.0)["predictions"]
    assert values["syntax"] == {"value": 24.0, "unit": "points", "band": BANDS[2], "bandIndex": 2, "numberCategory": CATEGORIES[2],
                                "numberCategoryIndex": 2, "modelSum": 12.8 + 4.4}
    assert values["territory"] == {"left": 17.9, "right": 6.1, "unit": "points", "modelLeft": 12.8, "modelRight": 4.4}
    assert set(values["screening"]) == {"call", "cutoffs", "basis"} and values["screening"]["cutoffs"] == CUTOFFS
    assert '"Zero"' in values["screening"]["basis"] and "syntax.modelSum" in values["screening"]["basis"]
    assert values["intermediateToHigh"]["threshold"] == CUT
    assert set(values["totalSource"]) == {"method", "note", "modelHeads"}
    assert values["totalSource"]["method"] == "left + right, scaled to the screening cut-offs"
    assert values["totalSource"]["modelHeads"] == {"syntax": 19.0, "syntax_left": 12.8, "syntax_right": 4.4}


def test_the_separate_total_of_the_network_decides_nothing(service):
    seen = []
    for own in (0.0, 16.0, 30.0, 99.0):
        stored = _stored(service, 9.0, 7.0, own)
        assert stored["predictions"]["totalSource"].pop("modelHeads")["syntax"] == own
        seen.append(stored)
    assert all(item == seen[0] for item in seen)


def test_the_page_explains_the_number_and_the_class(service):
    english, french = (page.replace(".<br>", ". ") for page in _pages(_stored(service, 12.8, 4.4)))
    assert "Total = left + right: 17.9 + 6.1 = 24.0<" in english
    assert "18 validation studies" in english and "18 studies" not in english  # as in the model facts and the README
    assert "18 examens de validation" in french and "18 examens avec" not in french
    assert "Total = gauche + droite : 17,9 + 6,1 = 24,0<" in french
    assert ("The screening cut-offs are on the model's own sum: 16.18 and 26.38. The score shown is that sum, scaled so that they "
            "fall at 23 and 33; the unscaled sum is stored as modelSum. Both cut-offs come from the validation set: the first was "
            "matched to the model's earlier screening cut-off, and the second has the highest Matthews correlation, on only 18 validation studies with a "
            "reference of 33 or more. The decision to use them was taken after test results had been seen. "
            "On the test set (496 studies), the mean absolute error of the score shown is 4.27 points, against 3.54 before scaling "
            "(MHI: 5.56 against 4.52). Results shown from 23 to 32 were 7.9 points above the reference on average (MHI: 8.8), "
            "those of 33 or more 4.9 above, and those under 23 0.6 above. For a reference of 33 or more, the score shown was still 4.1 points below it on average (MHI: 5.0). An estimated score of 0 does not mean no lesion: 16 of 146 results shown under 0.5 had a reference above 0, up to 9.5. "
            "SYNTAX score 23 or more: sensitivity 89% (47/53), negative predictive value 98% (394/400), positive predictive "
            "value 49% (47/96), and 38% (15/40) in the MHI test studies alone. Of the results from 23 to 32, only 17 of 59 had a "
            "reference of 23 or more (MHI: 7 of 30). "
            "SYNTAX score 33 or more: sensitivity 82% (18/22), negative predictive value 99% (455/459), positive predictive "
            "value 49% (18/37), and 50% (5/10) in the MHI test studies alone. ") in english
    assert ("Les seuils de dépistage portent sur la somme propre du modèle : 16,18 et 26,38. Le score affiché est cette somme, mise "
            "à l'échelle pour qu'ils tombent à 23 et à 33 ; la somme avant mise à l'échelle est conservée sous modelSum. Les deux "
            "seuils viennent de l'ensemble de validation : le premier a été apparié au seuil de dépistage précédent du modèle, et le second a la "
            "corrélation de Matthews la plus élevée, sur seulement 18 examens de validation avec une référence de 33 ou plus. La décision de "
            "les utiliser a été prise après avoir vu des résultats du test. "
            "Dans le test (496 examens), l'erreur absolue moyenne du score affiché est de 4,27 points, contre 3,54 avant mise à "
            "l'échelle (ICM : 5,56 contre 4,52). Les résultats affichés de 23 à 32 dépassaient la référence de 7,9 points en "
            "moyenne (ICM : 8,8), ceux de 33 ou plus de 4,9, et ceux sous 23 de 0,6. Pour une référence de 33 ou plus, le score affiché restait en moyenne 4,1 points sous celle-ci (ICM : 5,0). Un score estimé de 0 ne veut pas dire absence de lésion : 16 résultats sur 146 affichés sous 0,5 avaient une référence au-dessus de 0, jusqu'à 9,5. "
            "Score SYNTAX de 23 ou plus : sensibilité 89\u00a0% (47/53), valeur prédictive négative 98\u00a0% (394/400), valeur "
            "prédictive positive 49\u00a0% (47/96), et 38\u00a0% (15/40) dans les seuls examens de test de l'ICM. Parmi les "
            "résultats de 23 à 32, seulement 17 sur 59 avaient une référence de 23 ou plus (ICM : 7 sur 30). "
            "Score SYNTAX de 33 ou plus : sensibilité 82\u00a0% (18/22), valeur prédictive négative 99\u00a0% (455/459), valeur "
            "prédictive positive 49\u00a0% (18/37), et 50\u00a0% (5/10) dans les seuls examens de test de l'ICM. ") in french


SCREENING = cases.CLASS_MAPPING["syntax_category"]["screening_left_plus_right"]


def test_the_stated_performance_is_that_of_the_constants():
    """One block (models/class_mapping.json) gives the figures of the report, the model facts and the README."""
    assert SCREENING["cutoffs"] == {"intermediate_or_higher": CUT, "high": HIGH}
    test, mhi = SCREENING["testSet"], SCREENING["testSet"]["cohorts"]["mhi"]
    facts = json.loads((ROOT / "data" / "model_facts.json").read_text(encoding="utf-8"))["en"]
    readme = (ROOT / "README.md").read_text(encoding="utf-8")
    warnings = facts["Warnings"]
    for text in (warnings["Performance"] + warnings["Known_bias"], readme):
        for cut in ("intermediate_or_higher", "high"):
            for name in ("sensitivity", "specificity", "npv", "ppv"):
                hit, among = test[cut][name]
                assert f"{hit}/{among}" in text, (cut, name)
            hit, among = mhi[cut]["ppv"]
            assert f"{hit}/{among}" in text, (cut, "MHI")
        for group, results in (("all", test["betweenTheCutoffs"]), ("mhi", mhi["betweenTheCutoffs"])):
            assert "{} of {}".format(*results["reference23OrMore"]) in text, group
        assert "18 validation studies" in text and "18 studies" not in text
        zero = test["resultsUnderHalfAPoint"]
        assert re.search(rf"{zero['referenceAbove0']} of (the )?{zero['results']} ", text) and str(zero["highestReference"]) in text
        for shown in (test["shownScore"], mhi["shownScore"]):
            assert str(shown["biasByResult"]["from23To32"]) in text, "bias by result"
        for value in (test["mae"], *(cohort["mae"] for cohort in test["cohorts"].values())):
            assert f"{value:.2f}" in text, value
        for name in ("reference23To32", "reference33OrMore"):
            assert str(-test["biasByReference"][name]) in text, name
        for shown in (test["shownScore"], *(cohort["shownScore"] for cohort in test["cohorts"].values())):
            assert f"{shown['mae']:.2f}" in text, shown
        for value in test["shownScore"]["biasByReference"].values():
            assert str(abs(value)) in text, value
    openapi = json.loads((ROOT / "docs" / "openapi.json").read_text(encoding="utf-8"))
    example = openapi["paths"]["/inference/model-facts"]["get"]["responses"]["200"]["content"]["application/json"]["example"]["data"]
    assert example["en"] == facts
    for text in (json.dumps(facts), readme.split("## Changelog")[0], (ROOT / "docs" / "openapi.json").read_text(encoding="utf-8")):
        assert "modelSum" in text and "ROC curve" not in text and "Matthews" in text


PREDICTIONS = os.environ.get("SYNTAX_PREDICTIONS_DIR")
REFERENCE_GROUPS = (("reference0", 0, 0.5), ("reference1To22", 0.5, 23), ("reference23To32", 23, 33), ("reference33OrMore", 33, 1000))
RESULT_GROUPS = (("under23", 0, 23), ("from23To32", 23, 33), ("from33", 33, 1000))


def aggregate(folder):
    """Per cohort: counts of studies by reference group and result shown, and sums of the errors over whole groups."""
    cohorts = {}
    with open(Path(folder) / "test.csv", encoding="utf-8") as fp:
        for row in csv.DictReader(fp):
            total = max(0.0, float(row["left"])) + max(0.0, float(row["right"]))
            cohorts.setdefault(row["cohort"], []).append((total, scores_shown(total, 0.0, CUTOFFS)[0], float(row["ref"])))
    out = {"about": "Merged held-out test set, counts and sums over groups of studies. No row is a study.", "cohorts": {}}
    for name in sorted(cohorts):
        found = cohorts[name]
        counts = {ref: {res: sum(a <= r < b and c <= shown < d for _, shown, r in found) for res, c, d in RESULT_GROUPS}
                  for ref, a, b in REFERENCE_GROUPS}
        sums = lambda pick: {"modelSum": round(sum(t - r for t, s, r in found if pick(s, r)), 1),
                             "shownScore": round(sum(s - r for t, s, r in found if pick(s, r)), 1)}
        zero = [r for _, shown, r in found if shown < 0.5]
        out["cohorts"][name] = {
            "studiesByReferenceAndResult": counts,
            "sumOfAbsoluteErrors": {"modelSum": round(sum(abs(round(t, 1) - r) for t, _, r in found), 1),
                                    "shownScore": round(sum(abs(s - r) for _, s, r in found), 1)},
            "sumOfErrorsByReference": {ref: sums(lambda s, r: a <= r < b) for ref, a, b in REFERENCE_GROUPS},
            "sumOfErrorsByResult": {res: sums(lambda s, r: c <= s < d) for res, c, d in RESULT_GROUPS},
            "resultsUnderHalfAPoint": {"results": len(zero), "referenceAbove0": sum(r > 0 for r in zero)}}
    return out


@pytest.mark.skipif(not PREDICTIONS, reason="SYNTAX_PREDICTIONS_DIR: folder with val.csv and test.csv "
                                            "(cohort, left, right, ref: the predictions of the checkpoint), not in the repository")
def test_the_committed_aggregate_is_that_of_the_predictions():
    """tests/fixtures/test_set_aggregate.json holds counts and sums over groups, never a study. scripts/tests/test_release_model.py
    derives the stated figures from it in CI."""
    assert json.loads((ROOT / "tests" / "fixtures" / "test_set_aggregate.json").read_text(encoding="utf-8")) == aggregate(PREDICTIONS)


@pytest.mark.skipif(not PREDICTIONS, reason="SYNTAX_PREDICTIONS_DIR, as above")
def test_the_constants_are_those_of_the_predictions():
    """Derives every figure of `screening_left_plus_right` again from the predictions of the served checkpoint."""
    def rows(name, cohort=None):
        with open(Path(PREDICTIONS) / f"{name}.csv", encoding="utf-8") as fp:
            return [(max(0.0, float(row["left"])) + max(0.0, float(row["right"])), float(row["ref"]))
                    for row in csv.DictReader(fp) if cohort in (None, row["cohort"])]

    def performance(found, cut, limit):
        sick, called = [r >= limit for _, r in found], [s >= cut for s, _ in found]
        both = sum(a and b for a, b in zip(sick, called))
        neither = sum(not a and not b for a, b in zip(sick, called))
        return {"sensitivity": [both, sum(sick)], "specificity": [neither, len(found) - sum(sick)],
                "npv": [neither, len(found) - sum(called)], "ppv": [both, sum(called)]}

    def by_reference(found, value):
        groups = (("reference0", 0, 0.5), ("reference1To22", 0.5, 23), ("reference23To32", 23, 33), ("reference33OrMore", 33, 1000))
        errors = {name: [value(s) - r for s, r in found if low <= r < high] for name, low, high in groups}
        return {name: round(sum(some) / len(some), 1) for name, some in errors.items()}

    def shown(total):
        return scores_shown(total, 0.0, CUTOFFS)[0]

    def by_result(found):
        groups = (("under23", 0, 23), ("from23To32", 23, 33), ("from33", 33, 1000))
        errors = {name: [shown(s) - r for s, r in found if low <= shown(s) < high] for name, low, high in groups}
        return {name: round(sum(some) / len(some), 1) for name, some in errors.items()}

    def shown_score(found):
        errors = [shown(s) - r for s, r in found]
        return {"mae": round(sum(map(abs, errors)) / len(errors), 2), "bias": round(sum(errors) / len(errors), 2),
                "biasByReference": by_reference(found, shown), "biasByResult": by_result(found)}

    def figures(found):
        between = [r for s, r in found if CUT <= s < HIGH]
        return {"studies": len(found), "mae": round(sum(abs(round(s, 1) - r) for s, r in found) / len(found), 2),
                "bias": round(sum(s - r for s, r in found) / len(found), 2),
                "intermediate_or_higher": performance(found, CUT, 23), "high": performance(found, HIGH, 33),
                "betweenTheCutoffs": {"reference23OrMore": [sum(r >= 23 for r in between), len(between)]},
                "shownScore": shown_score(found)}

    stated = copy.deepcopy(SCREENING["testSet"])
    stated.pop("note")
    zero = [r for s, r in rows("test") if shown(s) < 0.5]
    assert stated.pop("resultsUnderHalfAPoint") == {"results": len(zero), "referenceAbove0": sum(r > 0 for r in zero),
                                                    "highestReference": max(zero)}
    test = rows("test")
    assert stated.pop("biasByReference") == by_reference(test, lambda total: total)
    assert stated.pop("cohorts") == {name: figures(rows("test", name)) for name in ("cardiosyntax", "mhi")}
    assert stated == figures(test)
    validation = rows("val")
    assert len(validation) == 340 and SCREENING["highCutoffStudies"] == sum(r >= 33 for _, r in validation) == 18
    assert performance(validation, CUT, 23)["sensitivity"] == [36, 43]
    assert performance(validation, HIGH, 33)["sensitivity"] == [13, 18]


def test_the_negative_predictive_values_of_the_summary():
    cohorts = SCREENING["testSet"]["cohorts"]
    shares = [f"{hit / among:.2f}" for hit, among in
              (cohorts[name]["intermediate_or_higher"]["npv"] for name in ("cardiosyntax", "mhi"))]
    assert " and ".join(shares) in RULE_OUT[0] and shares == ["0.99", "0.97"]


def test_the_openapi_example_is_what_the_model_writes(service):
    document = json.loads((ROOT / "docs" / "openapi.json").read_text(encoding="utf-8"))
    body = document["paths"]["/inference/render-report"]["post"]["requestBody"]["content"]["application/json"]
    example = body["example"]["result"] if "example" in body else next(iter(body["examples"].values()))["value"]["result"]
    assert example["predictions"]["screening"]["call"] == "intermediate_or_higher"
    for page, word in zip(_pages(example), (BANDS[2], BANDS_FR[2])):
        assert word in page


def test_the_summary_fits_the_400_characters_the_viewer_shows(service):
    for total in (0.0, 0.3, 9.9, 16.0, 16.17, CUT, 18.0, 22.9, 26.37, HIGH, 28.0, 39.0, 60.0, 140.0):
        for text in service._recommendations(cases._preds(1.0, total, 0.0, cases.SEVERITY[0])).values():
            assert len(re.sub(r"</?strong>", "", text)) <= 400, (len(re.sub(r"</?strong>", "", text)), text)


HEADS = {"syntax": 1, "syntax_left": 1, "syntax_right": 1, "syntax_category": 4, "syntax_left_category": 4, "syntax_right_category": 3}


def _outputs(**changed):
    """What the network gives, one row per head. `changed`: head -> the value put in its first place."""
    import torch
    return {head: torch.tensor([[changed.get(head, 10.0)] + [0.5] * (size - 1)]) for head, size in HEADS.items()}


@pytest.mark.parametrize("head", HEADS)
@pytest.mark.parametrize("value", [float("nan"), float("inf"), float("-inf")])
def test_a_non_finite_output_of_the_network_is_an_error(monkeypatch, service, head, value):
    """Checked before the clamp at 0, which would turn -inf into a score of 0. Through the real _postprocess and the endpoint."""
    from fastapi.testclient import TestClient

    import main
    with pytest.raises(ValueError, match=f"no usable {head} "):
        service._format_predictions(service._postprocess(_outputs(**{head: value})))
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    monkeypatch.setattr(CustomPredictionService, "_decode_dicoms", lambda self, request: [])
    for outputs, status in ((_outputs(), 200), (_outputs(**{head: value}), 500)):
        monkeypatch.setattr(CustomPredictionService, "_run_inference", lambda self, *args, **kwargs: outputs)
        for mode in ("JSON", "HTML"):
            response = TestClient(main.app).post("/inference/predict", json={"outputMode": mode})
            assert response.status_code == status, response.text
            assert status == 200 or (response.json()["errorCode"] == "PROCESSING_ERROR" and "SYNTAX score" not in response.text)


@pytest.mark.parametrize("head", ["syntax", "syntax_left", "syntax_right"])
@pytest.mark.parametrize("value", [float("nan"), float("inf"), float("-inf"), None])
def test_a_missing_or_non_finite_score_gives_no_report(service, head, value):
    preds = {**cases._preds(20.0, 10.0, 5.0, cases.SEVERITY[0]), head: value}
    with pytest.raises(ValueError, match=head):
        service._format_predictions(preds)


@pytest.mark.parametrize("case", [case for version in BEFORE.values() for case in version])
def test_a_result_stored_before_keeps_its_page(service, case):
    """The fixtures were written by the 6.0.6, the 6.0.7 and the 6.1.0 code."""
    assert CustomPredictionService.report_html(case["result"]) == case["html"]
    assert CustomPredictionService.report_html(case["result"], "fr") == case["htmlFr"]


# Invented scores, given to the builders of the readers: file name (the model's sum), separate total, left, right, severity.
SAMPLES = [
    ("sum-0", 0.0, 0.0, 0.0, [0.90, 0.08, 0.015, 0.005]),
    ("sum-12.0", 11.6, 8.5, 3.5, [0.03, 0.77, 0.15, 0.05]),
    ("sum-16.17", 15.3, 11.84, 4.33, [0.03, 0.77, 0.15, 0.05]),
    ("sum-16.18", 15.4, 11.85, 4.33, [0.02, 0.58, 0.29, 0.11]),
    ("sum-20.0", 19.2, 14.6, 5.4, [0.02, 0.58, 0.29, 0.11]),
    ("sum-26.38", 27.6, 19.3, 7.08, [0.01, 0.29, 0.40, 0.30]),
    ("sum-31.0", 30.2, 22.0, 9.0, [0.01, 0.29, 0.40, 0.30]),
]


@pytest.mark.parametrize("name, own, left, right, severity", SAMPLES)
def test_the_samples_of_the_contract_are_what_the_model_writes(service, name, own, left, right, severity):
    """docs/deepcoro-syntax-6.2.0-contract.md describes these files. Byte for byte."""
    preds = cases._preds(own, left, right, severity)
    result = JsonPredictionResponse(diagnosis=service._diagnosis_text(preds), predictions=service._format_predictions(preds),
                                    modelRecommendations=service._recommendations(preds)).model_dump()
    stored = (ROOT / "tests" / "fixtures" / "reports_6.2.0" / f"{name}.json").read_bytes()
    assert json.dumps(result, ensure_ascii=False, indent=1).encode("utf-8") == stored
    assert CustomPredictionService.report_html(json.loads(stored)) == service._render_html(preds, service._recommendations(preds))


def test_the_page_of_a_zero_result_has_the_badge_of_low(service):
    """The stored category stays "Zero"; the page never shows it as a badge."""
    for total in (0.0, 0.1, 0.3):
        stored = _stored(service, total)
        assert stored["predictions"]["syntax"]["band"] == "Zero" and stored["predictions"]["syntax"]["bandIndex"] == 0
        low = _pages(_stored(service, 12.0))
        for page, other, badge in zip(_pages(stored), low, ("Low (under 23)", "Faible (moins de 23)")):
            assert f'<span class="badge">{badge}</span>' in page
            assert re.findall(r"\.badge.*", page) == re.findall(r"\.badge.*", other)
            assert not re.search(r">(Zero|Nul)<", page)


def test_no_text_says_that_there_is_no_lesion(service):
    """16 of the 146 test results shown under 0.5 had a reference above 0. "Zero" is the category of the number."""
    for total in (0.0, 0.1, 0.3, 0.31):
        stored = _stored(service, total)
        for text in (json.dumps(stored, ensure_ascii=False), *_pages(stored)):
            text = re.sub(r"does not mean (that there is )?no lesion", "", text)
            assert not re.search(r"no lesion|lesion counted|aucune lésion|lésion comptée|\bnormal\b|SYNTAX score 0|SYNTAX de 0", text, re.I)


def test_a_head_of_minus_zero_is_not_printed(service):
    import torch
    preds = service._postprocess({"syntax": torch.tensor([[-0.0]]), "syntax_left": torch.tensor([[-0.0]]),
                                  "syntax_right": torch.tensor([[-0.0]]), "syntax_category": torch.zeros(1, 4)})
    assert "-0" not in json.dumps(service._format_predictions(preds)) and "-0" not in service._diagnosis_text(preds)


@pytest.mark.parametrize("left, right", [(-0.0, -0.0), (-0.0, 0.0), (0.0, -0.0), (-0.0, 12.0), (12.0, -0.0)])
def test_render_report_never_prints_minus_zero(service, left, right):
    """A stored -0.0 equals 0.0, so the result is accepted: the page says 0.0."""
    from fastapi.testclient import TestClient

    import main
    stored = _stored(service, left + 0.0, right + 0.0, own=0.0)
    heads = stored["predictions"]["totalSource"]["modelHeads"]
    expected = _pages(stored)
    heads.update(syntax=-0.0, syntax_left=left, syntax_right=right)
    for lang, page in zip(("en", "fr"), expected):
        response = TestClient(main.app).post(f"/inference/render-report?language={lang}", content=json.dumps({"result": stored}),
                                             headers={"content-type": "application/json"})
        assert response.status_code == 200, response.text
        html = base64.b64decode(response.json()["data"]["htmlBase64"]).decode("utf-8")
        assert html == page and not re.search(r"-0[.,]0", html)


def test_an_older_result_that_says_minus_zero_keeps_its_page(service):
    """Up to 6.0.6 a head at exactly -0.0 was printed as it is, in the page and in the diagnosis."""
    preds = cases._preds(-0.0, -0.0, 0.0, cases.SEVERITY[0])
    stored = json.loads(json.dumps({"diagnosis": service._diagnosis_text(preds, "own"), "predictions": service._format_predictions(preds, "own"),
                                    "modelRecommendations": {**service._recommendations(preds, "own"), "presentable": None}}))
    assert "-0.0" in stored["diagnosis"]
    assert CustomPredictionService.report_html(stored) == service._render_html(preds, service._recommendations(preds, "own"), None, "own")


def test_a_result_is_not_read_as_one_of_another_version(service):
    """`screening` tells 6.1.0 from 6.0.7, and `syntax.modelSum` 6.2.0 from 6.1.0."""
    new = _stored(service, 9.0, 8.5)
    as_610, as_607, call, cutoff, head, total, side = (copy.deepcopy(new) for _ in range(7))
    del as_610["predictions"]["syntax"]["modelSum"]
    del as_607["predictions"]["syntax"]["modelSum"], as_607["predictions"]["screening"]
    call["predictions"]["screening"]["call"] = "negative"
    cutoff["predictions"]["screening"]["cutoffs"]["high"] = 30.0
    head["predictions"]["totalSource"]["modelHeads"]["syntax_left"] = 9.5
    total["predictions"]["syntax"]["value"] = 17.5
    side["predictions"]["territory"]["modelLeft"] = 9.1
    stored_610 = copy.deepcopy(BEFORE["6.1.0"][5]["result"])
    stored_610["predictions"]["syntax"]["modelSum"] = 17.2
    for result in (as_610, as_607, call, cutoff, head, total, side, stored_610):
        with pytest.raises(ResultError):
            CustomPredictionService.report_html(result)


def test_the_release_does_not_claim_the_outputs_of_an_earlier_one():
    manifest = json.loads((ROOT / "data" / "model_info.json").read_text(encoding="utf-8"))
    assert manifest["version"] == "6.2.0" and "sameOutputsAs" not in manifest["provenance"]
