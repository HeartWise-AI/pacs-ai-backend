"""6.1.0: the number is left + right as the network gives them; the word is a screening call on the unrounded sum."""
from __future__ import annotations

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
from logic import CustomPredictionService  # noqa: E402
from report_input import ResultError  # noqa: E402

BEFORE = [case for version in ("6.0.6", "6.0.7") for case in
          json.loads((ROOT / "tests" / "fixtures" / f"reports_{version}.json").read_text(encoding="utf-8"))["cases"]]
CUT, HIGH = 16.18, 26.38  # on left + right
CALLS = ("negative", "intermediate_or_higher", "high")
BANDS = ("Zero", "Low (1-22)", "Intermediate (23-32)", "High (>=33)")
BANDS_FR = ("Nul", "Faible (1-22)", "Intermédiaire (23-32)", "Élevé (≥33)")
WORDS = {
    "negative": ("negative for SYNTAX ≥ 23", "négatif pour un SYNTAX ≥ 23"),
    "intermediate_or_higher": ("flagged for SYNTAX ≥ 23", "signalé pour SYNTAX ≥ 23"),
    "high": ("flagged for SYNTAX ≥ 33", "signalé pour SYNTAX ≥ 33"),
}
VERIFY = (", to verify", ", à vérifier")
STORED_BANDS = ("Zero", "Negative for SYNTAX ≥ 23", "Flagged for SYNTAX ≥ 23, to verify",
                "Flagged for SYNTAX ≥ 33, to verify")
ERROR_RATES = {  # at the end of the diagnosis
    "negative": "On the test set, 6 of 400 such results had a reference score of 23 or more.",
    "intermediate_or_higher": "On the test set, 7 of 10 such results had a reference score below 23.",
    "high": "On the test set, half of such results had a reference score below 33.",
}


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


def _body(page):
    return re.sub(r"<[^>]+>", " ", page.split("</head>")[1])


# left + right, number shown, conventional band of the number, call, and what is in brackets after the call (EN, FR)
AT_23 = ("model cut-off 16.18", "seuil du modèle 16,18")
AT_33 = ("model cut-off 26.38", "seuil du modèle 26,38")
CASES = [
    (0.0, 0.0, 0, "negative", *AT_23),
    (0.44, 0.4, 0, "negative", *AT_23),
    (0.5, 0.5, 1, "negative", *AT_23),
    (16.1, 16.1, 1, "negative", *AT_23),
    # shown as 16.2, and negative: the number before rounding is given
    (16.17, 16.2, 1, "negative", "16.17 before rounding, below the cut-off of 16.18",
     "16,17 avant arrondi, sous le seuil de 16,18"),
    (16.179, 16.2, 1, "negative", "16.17 before rounding, below the cut-off of 16.18",
     "16,17 avant arrondi, sous le seuil de 16,18"),
    (16.18, 16.2, 1, "intermediate_or_higher", *AT_23),
    (17.2, 17.2, 1, "intermediate_or_higher", *AT_23),
    (22.9, 22.9, 1, "intermediate_or_higher", *AT_23),
    (23.0, 23.0, 2, "intermediate_or_higher", *AT_23),
    (26.3, 26.3, 2, "intermediate_or_higher", *AT_23),
    (26.37, 26.4, 2, "intermediate_or_higher", "26.37 before rounding, below the cut-off of 26.38 for SYNTAX ≥ 33",
     "26,37 avant arrondi, sous le seuil de 26,38 pour SYNTAX ≥ 33"),
    (26.38, 26.4, 2, "high", *AT_33),
    (32.9, 32.9, 2, "high", *AT_33),
    (33.0, 33.0, 3, "high", *AT_33),
    (61.2, 61.2, 3, "high", *AT_33),
]


@pytest.mark.parametrize("raw, shown, band, call, why, why_fr", CASES)
def test_every_surface_gives_the_number_and_the_call(service, raw, shown, band, call, why, why_fr):
    stored = _stored(service, raw)
    values = stored["predictions"]
    index = 0 if band == 0 else 1 + CALLS.index(call)
    assert values["syntax"] == {"value": shown, "unit": "points", "band": STORED_BANDS[index], "bandIndex": index,
                                "numberCategory": BANDS[band], "numberCategoryIndex": band}
    assert (values["screening"]["call"], values["screening"]["cutoffs"]) == \
        (call, {"intermediate_or_higher": CUT, "high": HIGH})
    assert values["intermediateToHigh"]["positive"] is (call != "negative")
    assert values["intermediateToHigh"]["threshold"] == CUT

    verify = ("", "") if call == "negative" else VERIFY
    english = f"Screening: {WORDS[call][0]} ({why}){verify[0]}"
    french = f"Dépistage : {WORDS[call][1]} ({why_fr}){verify[1]}"
    zero, zero_fr = (" (Zero)", " (nul)") if band == 0 else ("", "")
    comma = str(shown).replace(".", ",")
    assert stored["diagnosis"] == (f"DeepCORO-SYNTAX: modified SYNTAX = {shown} points{zero} | total = left {shown} + right 0.0 | "
                                   f"{english} | {ERROR_RATES[call]}")
    recommendations = stored["modelRecommendations"]
    assert recommendations["en"].startswith(f"<strong>Estimated modified SYNTAX: {shown} points{zero}. {english}.</strong> ")
    assert recommendations["fr"].startswith(f"<strong>Score SYNTAX modifié estimé : {comma} points{zero_fr}. {french}.</strong> ")

    pages = _pages(stored)
    badges = ("Zero", "Nul") if band == 0 else ("Screening negative for SYNTAX ≥ 23", "Dépistage négatif pour un SYNTAX ≥ 23") \
        if call == "negative" else tuple(word[0].upper() + word[1:] + verify for word, verify in zip(WORDS[call], VERIFY))
    colour = {"negative": "#27ae60", "intermediate_or_higher": "#e67e22", "high": "#c0392b"}[call]
    for page, number, badge, sentence, text in zip(pages, (str(shown), comma), badges, (english, french),
                                                   (recommendations["en"], recommendations["fr"])):
        assert f'<div class="val">{number}</div>' in page and f'<span class="badge">{badge}</span>' in page
        assert f"background:{colour};}}" in page and f">{sentence}</div>" in page and text in page


@pytest.mark.parametrize("raw", [case[0] for case in CASES])
def test_no_text_names_the_conventional_category_or_another_call(service, raw):
    """"Intermediate (23-32)" beside 17 cannot be understood, and "Low" beside a positive screen contradicts it."""
    stored = _stored(service, raw)
    call = stored["predictions"]["screening"]["call"]
    pages = [_body(page) for page in _pages(stored)]
    recommendations = stored["modelRecommendations"]
    for text in (stored["diagnosis"], recommendations["en"], recommendations["fr"], *pages):
        for name in (*BANDS[1:], *BANDS_FR[1:], "category", "catégorie", "onsistent with", "ompatible avec", "escaled", "ecalibr"):
            assert name not in text, name
        for other, words in WORDS.items():
            if other != call:
                assert not any(word in text for word in words), (other, text)


def test_the_call_follows_the_unrounded_sum_and_the_number_category_the_number_shown(service):
    values = [i / 100.0 for i in range(6001)]
    for edge in (0.45, 0.5, CUT, 22.95, 23.0, HIGH, 32.95, 33.0):
        values += [edge, math.nextafter(edge, 0), math.nextafter(edge, 99)]
    last = 0
    for raw in sorted(values):
        result = service._format_predictions(cases._preds(60.0 - min(raw, 60.0), raw, 0.0, cases.SEVERITY[0]))
        shown, index = result["syntax"]["value"], CALLS.index(result["screening"]["call"])
        assert shown == round(raw, 1)
        assert index == (raw >= CUT) + (raw >= HIGH) and index >= last, raw
        assert result["intermediateToHigh"]["positive"] is (index > 0)
        assert result["syntax"]["numberCategoryIndex"] == sum(shown >= limit for limit in (0.5, 23.0, 33.0)), raw
        assert result["syntax"]["bandIndex"] == (0 if shown < 0.5 else 1 + index), raw
        assert result["syntax"]["bandIndex"] >= result["syntax"]["numberCategoryIndex"]  # never more reassuring
        assert shown < 23.0 or index > 0  # a number of 23 or more is never "negative for 23"
        assert shown < 33.0 or index == 2
        last = index


def test_the_number_is_the_sum_of_the_territories_as_the_network_gives_them(service):
    rng = random.Random(608)
    for _ in range(5000):
        left, right = (cases.float32(rng.uniform(0, top)) for top in (40, 25))
        values = service._format_predictions(cases._preds(5.0, left, right, cases.SEVERITY[0]))
        total, a, b = values["syntax"]["value"], values["territory"]["left"], values["territory"]["right"]
        assert total == round(left + right, 1) and Decimal(str(a)) + Decimal(str(b)) == Decimal(str(total))
        assert abs(a - left) <= 0.1001 and abs(b - right) <= 0.1001


def test_the_separate_total_of_the_network_decides_nothing(service):
    seen = []
    for own in (0.0, 16.0, 30.0, 99.0):
        stored = _stored(service, 9.0, 7.0, own)
        assert stored["predictions"]["totalSource"].pop("modelHeads")["syntax"] == own
        seen.append(stored)
    assert seen[0]["predictions"]["screening"]["call"] == "negative" and all(item == seen[0] for item in seen)


def test_the_stored_fields(service):
    values = _stored(service, 12.8, 4.4, 19.0)["predictions"]
    assert values["syntax"] == {"value": 17.2, "unit": "points", "band": STORED_BANDS[2], "bandIndex": 2,
                                "numberCategory": "Low (1-22)", "numberCategoryIndex": 1}
    assert values["territory"] == {"left": 12.8, "right": 4.4, "unit": "points"}
    assert set(values["screening"]) == {"call", "cutoffs", "basis"}
    assert values["screening"]["basis"].startswith("left + right, before rounding.")
    assert set(values["totalSource"]) == {"method", "note", "modelHeads"}
    assert values["totalSource"]["method"] == "left + right"  # the string of 6.0.7: the total is made the same way
    assert values["totalSource"]["modelHeads"] == {"syntax": 19.0, "syntax_left": 12.8, "syntax_right": 4.4}
    assert "has not been evaluated" not in values["totalSource"]["note"]


def test_the_page_explains_the_number_and_the_call(service):
    english, french = (page.replace(".<br>", ". ") for page in _pages(_stored(service, 12.8, 4.4)))
    assert "Total = left + right: 12.8 + 4.4 = 17.2<" in english
    assert "Total = gauche + droite : 12,8 + 4,4 = 17,2<" in french
    assert ("The number is the model's estimate, and it underestimates high scores: on the test set (496 studies) by 5.1 points "
            "on average for a reference of 23 to 32, and by 10.7 for 33 or more. The screening call is not read from the usual "
            "limits of 23 and 33 but from the model's own cut-offs on left + right. They were chosen on the validation set; "
            "the decision to use them was taken after test results had been seen. "
            "SYNTAX ≥ 23, from 16.18: sensitivity 89% (47/53), negative predictive value 98% (394/400), positive predictive "
            "value 49% (47/96), and 38% (15/40) in the MHI test studies alone. Between the two cut-offs, only 17 of 59 results "
            "had a reference of 23 or more (MHI: 7 of 30). "
            "SYNTAX ≥ 33, from 26.38: sensitivity 82% (18/22), negative predictive value 99% (455/459), positive predictive "
            "value 49% (18/37), and 50% (5/10) in the MHI test studies alone. The second cut-off is uncertain: it was set on only "
            "18 validation studies with a reference of 33 or more (the 22 are test studies). ") in english
    assert ("Le nombre est l'estimation du modèle, qui sous-estime les scores élevés : dans le test (496 examens), de 5,1 points "
            "en moyenne pour une référence de 23 à 32, et de 10,7 pour 33 ou plus. Le dépistage ne se lit pas aux limites "
            "habituelles de 23 et 33, mais aux seuils propres au modèle sur gauche + droite. Ils ont été choisis sur l'ensemble "
            "de validation ; la décision de les utiliser a été prise après avoir vu des résultats du test. "
            "SYNTAX ≥ 23, à partir de 16,18 : sensibilité 89\u00a0% (47/53), valeur prédictive négative 98\u00a0% "
            "(394/400), valeur prédictive positive 49\u00a0% (47/96), et 38\u00a0% (15/40) dans les seuls examens de test de "
            "l'ICM. Entre les deux seuils, seulement 17 résultats sur 59 avaient une référence de 23 ou plus (ICM : 7 sur 30). "
            "SYNTAX ≥ 33, à partir de 26,38 : sensibilité 82\u00a0% (18/22), valeur prédictive négative 99\u00a0% (455/459), "
            "valeur prédictive positive 49\u00a0% (18/37), et 50\u00a0% (5/10) dans les seuls examens de test de l'ICM. Le second "
            "seuil est incertain : il a été fixé sur seulement 18 examens de validation avec une référence de 33 ou plus (les 22 "
            "sont des examens de test). ") in french
    assert "has not been evaluated" not in english and "n'a pas été évaluée" not in french


ENDINGS = {
    "negative": (
        "The model's value here is rule-out: negative predictive value was 0.99 and 0.97 in the two held-out cohorts. Confirm "
        "against the images; the model underestimates high scores, so a result just under the cut-off deserves a closer look.",
        "Utile pour l'exclusion : valeur prédictive négative de 0,99 et 0,97 dans les deux cohortes de test. Confirmer sur les "
        "images ; le modèle sous-estime les scores élevés : un résultat juste sous le seuil mérite un examen attentif."),
    "intermediate_or_higher": (
        "The cut-off is below 23 because the model underestimates high scores. On the test set, 7 of 10 such results had a "
        "reference score below 23. Confirm against the images before any decision; if confirmed, refer to the Heart Team.",
        "Le seuil est sous 23 car le modèle sous-estime les scores élevés. Dans le test, 7 résultats semblables sur 10 "
        "avaient une référence sous 23. Confirmer sur les images avant toute décision ; si confirmé, référer à l'équipe cardiaque."),
    "high": (
        "The cut-off is below 33 because the model underestimates high scores. On the test set, half of such results had a "
        "reference score below 33. Confirm against the images before any decision; if confirmed, refer to the Heart Team.",
        "Le seuil est sous 33 car le modèle sous-estime les scores élevés. Dans le test, la moitié des résultats semblables "
        "avaient une référence sous 33. Confirmer sur les images avant toute décision ; si confirmé, référer à l'équipe cardiaque."),
}


@pytest.mark.parametrize("raw, call", [(0.0, "negative"), (16.17, "negative"), (CUT, "intermediate_or_higher"),
                                       (26.37, "intermediate_or_higher"), (HIGH, "high"), (45.0, "high")])
def test_what_the_summary_says_after_the_call(service, raw, call):
    recommendations = _stored(service, raw)["modelRecommendations"]
    assert tuple(recommendations[lang].split("</strong> ")[1] for lang in ("en", "fr")) == ENDINGS[call]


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
        for value in (test["mae"], *(cohort["mae"] for cohort in test["cohorts"].values())):
            assert f"{value:.2f}" in text, value
        for name in ("reference23To32", "reference33OrMore"):
            assert str(-test["biasByReference"][name]) in text, name
    for text in (json.dumps(facts), readme.split("## Changelog")[0], (ROOT / "docs" / "openapi.json").read_text(encoding="utf-8")):
        assert "rescal" not in text and "recalib" not in text


PREDICTIONS = os.environ.get("SYNTAX_PREDICTIONS_DIR")


@pytest.mark.skipif(not PREDICTIONS, reason="SYNTAX_PREDICTIONS_DIR: folder with val.csv and test.csv "
                                            "(cohort, left, right, ref: the predictions of the checkpoint), not in the repository")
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

    def figures(found):
        between = [r for s, r in found if CUT <= s < HIGH]
        return {"studies": len(found), "mae": round(sum(abs(round(s, 1) - r) for s, r in found) / len(found), 2),
                "bias": round(sum(s - r for s, r in found) / len(found), 2),
                "intermediate_or_higher": performance(found, CUT, 23), "high": performance(found, HIGH, 33),
                "betweenTheCutoffs": {"reference23OrMore": [sum(r >= 23 for r in between), len(between)]}}

    stated = copy.deepcopy(SCREENING["testSet"])
    stated.pop("note")
    test = rows("test")
    by_reference = {}
    for name, low, high in (("reference0", 0, 0.5), ("reference1To22", 0.5, 23), ("reference23To32", 23, 33),
                            ("reference33OrMore", 33, 1000)):
        errors = [s - r for s, r in test if low <= r < high]
        by_reference[name] = round(sum(errors) / len(errors), 1)
    assert stated.pop("biasByReference") == by_reference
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
    assert " and ".join(shares) in ENDINGS["negative"][0] and shares == ["0.99", "0.97"]


def test_the_openapi_example_is_what_the_model_writes(service):
    document = json.loads((ROOT / "docs" / "openapi.json").read_text(encoding="utf-8"))
    body = document["paths"]["/inference/render-report"]["post"]["requestBody"]["content"]["application/json"]
    example = body["example"]["result"] if "example" in body else next(iter(body["examples"].values()))["value"]["result"]
    assert example["predictions"]["screening"]["call"] == "intermediate_or_higher"
    for page, word in zip(_pages(example), WORDS["intermediate_or_higher"]):
        assert word in page


def test_the_summary_fits_the_400_characters_the_viewer_shows(service):
    for total in (0.0, 0.3, 9.9, 16.0, 16.17, CUT, 18.0, 22.9, 26.37, HIGH, 28.0, 39.0, 60.0, 140.0):
        for text in service._recommendations(cases._preds(1.0, total, 0.0, cases.SEVERITY[0])).values():
            assert len(re.sub(r"</?strong>", "", text)) <= 400, (len(re.sub(r"</?strong>", "", text)), text)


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
    """6.0.7 and 6.1.0 name the same method: `screening` tells them apart."""
    new = _stored(service, 9.0, 8.5)
    as_607, as_606, call, cutoff, head = (copy.deepcopy(new) for _ in range(5))
    del as_607["predictions"]["screening"]
    del as_606["predictions"]["screening"], as_606["predictions"]["totalSource"]
    call["predictions"]["screening"]["call"] = "negative"
    cutoff["predictions"]["screening"]["cutoffs"]["high"] = 30.0
    head["predictions"]["totalSource"]["modelHeads"]["syntax_left"] = 9.5
    stored_607 = copy.deepcopy(next(case["result"] for case in BEFORE if "totalSource" in case["result"]["predictions"]))
    stored_607["predictions"]["screening"] = new["predictions"]["screening"]
    for result in (as_607, as_606, call, cutoff, head, stored_607):
        with pytest.raises(ResultError):
            CustomPredictionService.report_html(result)


def test_the_release_does_not_claim_the_outputs_of_an_earlier_one():
    manifest = json.loads((ROOT / "data" / "model_info.json").read_text(encoding="utf-8"))
    assert manifest["version"] == "6.1.0" and "sameOutputsAs" not in manifest["provenance"]
