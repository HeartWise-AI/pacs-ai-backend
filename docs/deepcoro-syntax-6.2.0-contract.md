# DeepCORO-SYNTAX 6.2.0: what a stored result holds

For the builders of the viewer, study-service and the chat. Source: pacs-ai-backend PR #924. Every value and string below was written by the model's code from invented scores. The seven results are in `inference-models/DeepCORO-SYNTAX/tests/fixtures/reports_6.2.0/`; a test checks that the code still writes them, byte for byte.

## Rules

1. **Print `predictions.syntax.value` with `predictions.screening.call`.** They never contradict each other: `negative` is always under 23.0, `intermediate_or_higher` always 23.0 to 32.9, `high` always 33.0 or more.
2. **`predictions.territory.left` and `right` are the sides shown.** They add up to `syntax.value` to one decimal.
3. The model's own values are `syntax.modelSum`, `territory.modelLeft` and `territory.modelRight`: unrounded, floating point (26.380000000000003 is possible). Do not print them beside the score.
4. **`screening.cutoffs` and `intermediateToHigh.threshold` are on the scale of `modelSum`.** Compare them with `modelSum` only, and do not print "cut-off 16.18" beside the score.
5. To tell the versions apart: `modelSum` in `predictions.syntax` means 6.2.0; `predictions.screening` without it means 6.1.0; `predictions.totalSource` without `screening` means 6.0.7; none of them, 6.0.6 or before.
6. Print one decimal always: 23.0, not 23. In French, a decimal comma.

## The score shown

`s` = `modelSum` = left + right of the network, each at least 0, unrounded.

| `s` | `syntax.value`, before rounding |
|---|---|
| below 16.18 | `s × 23 / 16.18` |
| 16.18 to below 26.38 | `23 + (s − 16.18) × 10 / 10.20` |
| 26.38 or more | `s + 6.62` |

Then rounded to one decimal; at most 22.9 when `s` is below 16.18, at most 32.9 when it is below 26.38. A reader that checks the number must allow for these two limits and compare to within 0.1.
Sides: `left = round(value × modelLeft / modelSum, 1)`, `right = value − left`; both 0.0 when `modelSum` is 0.

## Exact strings

| `bandIndex` | `syntax.band` (stored, English) | Badge of the French page | `numberCategory` (words of 6.1.0) |
|---|---|---|---|
| 0 | Zero | Faible (moins de 23) | Zero |
| 1 | Low (under 23) | Faible (moins de 23) | Low (1-22) |
| 2 | Intermediate (23–32), flagged by the model, to verify | Intermédiaire (23 à 32), signalé par le modèle, à vérifier | Intermediate (23-32) |
| 3 | High (33 or more), flagged by the model, to verify | Élevé (33 ou plus), signalé par le modèle, à vérifier | High (>=33) |

`23–32` has an en dash (U+2013). `bandIndex` 0 means `value` under 0.5; the call is then `negative`. **"Zero" is the category of the number. It does not mean that there is no lesion**: 16 of 146 such test results had a reference above 0, up to 9.5 points. Do not write "no lesion" or "normal". The model's page shows such a result with the badge and colour of Low ("Low (under 23)" / « Faible (moins de 23) »); the stored fields keep "Zero".

### The sentence

It is the `<strong>` part of `modelRecommendations.en` and `.fr`. `diagnosis` is English only: "DeepCORO-SYNTAX (modified SYNTAX score): " + the English sentence + the error rate.

| Model's sum | English | French |
|---|---|---|
| 0 | SYNTAX score under 23. Estimated score: 0. | Score SYNTAX inférieur à 23. Score estimé : 0. |
| 12.0 | SYNTAX score under 23. Estimated score: 17.1 (left 12.1 + right 5.0). | Score SYNTAX inférieur à 23. Score estimé : 17,1 (gauche 12,1 + droite 5,0). |
| 16.17 | SYNTAX score under 23. Estimated score: 22.9 (left 16.8 + right 6.1). | Score SYNTAX inférieur à 23. Score estimé : 22,9 (gauche 16,8 + droite 6,1). |
| 16.18 | SYNTAX score 23 or more (flagged by the model, to verify). Estimated score: 23.0 (left 16.8 + right 6.2). | Score SYNTAX de 23 ou plus (signalé par le modèle, à vérifier). Score estimé : 23,0 (gauche 16,8 + droite 6,2). |
| 20.0 | SYNTAX score 23 or more (flagged by the model, to verify). Estimated score: 26.7 (left 19.5 + right 7.2). | Score SYNTAX de 23 ou plus (signalé par le modèle, à vérifier). Score estimé : 26,7 (gauche 19,5 + droite 7,2). |
| 26.38 | SYNTAX score 33 or more (flagged by the model, to verify). Estimated score: 33.0 (left 24.1 + right 8.9). | Score SYNTAX de 33 ou plus (signalé par le modèle, à vérifier). Score estimé : 33,0 (gauche 24,1 + droite 8,9). |
| 31.0 | SYNTAX score 33 or more (flagged by the model, to verify). Estimated score: 37.6 (left 26.7 + right 10.9). | Score SYNTAX de 33 ou plus (signalé par le modèle, à vérifier). Score estimé : 37,6 (gauche 26,7 + droite 10,9). |
| 0.3 (shown 0.4, band Zero) | SYNTAX score under 23. Estimated score: 0.4 (left 0.3 + right 0.1). | Score SYNTAX inférieur à 23. Score estimé : 0,4 (gauche 0,3 + droite 0,1). |

A score shown as exactly 0 has no decimal and no sides in the sentence.

### After the sentence, in `modelRecommendations`

| Call | English | French |
|---|---|---|
| `negative` | The model's value here is rule-out: negative predictive value was 0.99 and 0.97 in the two held-out cohorts. Confirm against the images; a result just under 23 deserves a closer look. | Utile pour l'exclusion : valeur prédictive négative de 0,99 et 0,97 dans les deux cohortes de test. Confirmer sur les images ; un résultat juste sous 23 mérite un examen attentif. |
| `intermediate_or_higher` | On the test set, 7 of 10 results from 23 to 32 had a reference score below 23. Confirm against the images before any decision; if confirmed, refer to the Heart Team. | Dans le test, parmi les résultats de 23 à 32, 7 sur 10 avaient une référence sous 23. Confirmer sur les images avant toute décision ; si confirmé, référer à l'équipe cardiaque. |
| `high` | On the test set, half of the results of 33 or more had a reference score below 33. Confirm against the images before any decision; if confirmed, refer to the Heart Team. | Dans le test, parmi les résultats de 33 ou plus, la moitié avaient une référence sous 33. Confirmer sur les images avant toute décision ; si confirmé, référer à l'équipe cardiaque. |

### Error rate at the end of `diagnosis`

| Call | Text |
|---|---|
| `negative` | On the test set, 6 of 400 results under 23 had a reference score of 23 or more. |
| `intermediate_or_higher` | On the test set, 7 of 10 results from 23 to 32 had a reference score below 23. |
| `high` | On the test set, half of the results of 33 or more had a reference score below 33. |

### The same in every result

- `predictions.screening.basis`: "The model's own left + right (syntax.modelSum), before scaling and rounding. The cut-offs are on that scale and were chosen on the validation set. syntax.value is the same sum scaled so that they fall at 23 and 33, so its category (syntax.band) always agrees with the call; under 0.5 the band is "Zero" and the call negative. "Zero" is the category of the number: it does not mean that there is no lesion."
- `predictions.totalSource.method`: "left + right, scaled to the screening cut-offs"
- `predictions.totalSource.note`: "The total shown is modelSum, the model's left + right, scaled by straight lines: 0 stays 0, 16.18 becomes 23, 26.38 becomes 33, and 6.62 is added above. left and right are multiplied by one factor so that they add up to it; modelLeft and modelRight are the model's own. modelHeads.syntax is the total the network predicts separately: it decides nothing."
- `predictions.intermediateToHigh.note`: "Rule-out use. High NPV at modest PPV; a positive result is not confirmatory."

## Every stored field, for each case

The columns are the model's sum. `predictions.severityHead.probabilities` (four classes "0", "1-22", "23-32", ">=33") is not listed. `severityHead` is a separate output of the network and can differ from the score: do not print it beside the score.

| Path | 0 | 12.0 | 16.17 | 16.18 | 20.0 | 26.38 | 31.0 |
|---|---|---|---|---|---|---|---|
| `predictions.syntax.value` | 0.0 | 17.1 | 22.9 | 23.0 | 26.7 | 33.0 | 37.6 |
| `predictions.syntax.unit` | "points" | "points" | "points" | "points" | "points" | "points" | "points" |
| `predictions.syntax.band` | "Zero" | "Low (under 23)" | "Low (under 23)" | "Intermediate (23–32), flagged by the model, to verify" | "Intermediate (23–32), flagged by the model, to verify" | "High (33 or more), flagged by the model, to verify" | "High (33 or more), flagged by the model, to verify" |
| `predictions.syntax.bandIndex` | 0 | 1 | 1 | 2 | 2 | 3 | 3 |
| `predictions.syntax.numberCategory` | "Zero" | "Low (1-22)" | "Low (1-22)" | "Intermediate (23-32)" | "Intermediate (23-32)" | "High (>=33)" | "High (>=33)" |
| `predictions.syntax.numberCategoryIndex` | 0 | 1 | 1 | 2 | 2 | 3 | 3 |
| `predictions.syntax.modelSum` | 0.0 | 12.0 | 16.17 | 16.18 | 20.0 | 26.380000000000003 | 31.0 |
| `predictions.territory.left` | 0.0 | 12.1 | 16.8 | 16.8 | 19.5 | 24.1 | 26.7 |
| `predictions.territory.right` | 0.0 | 5.0 | 6.1 | 6.2 | 7.2 | 8.9 | 10.9 |
| `predictions.territory.unit` | "points" | "points" | "points" | "points" | "points" | "points" | "points" |
| `predictions.territory.modelLeft` | 0.0 | 8.5 | 11.84 | 11.85 | 14.6 | 19.3 | 22.0 |
| `predictions.territory.modelRight` | 0.0 | 3.5 | 4.33 | 4.33 | 5.4 | 7.08 | 9.0 |
| `predictions.screening.call` | "negative" | "negative" | "negative" | "intermediate_or_higher" | "intermediate_or_higher" | "high" | "high" |
| `predictions.screening.cutoffs.intermediate_or_higher` | 16.18 | 16.18 | 16.18 | 16.18 | 16.18 | 16.18 | 16.18 |
| `predictions.screening.cutoffs.high` | 26.38 | 26.38 | 26.38 | 26.38 | 26.38 | 26.38 | 26.38 |
| `predictions.intermediateToHigh.positive` | false | false | false | true | true | true | true |
| `predictions.intermediateToHigh.threshold` | 16.18 | 16.18 | 16.18 | 16.18 | 16.18 | 16.18 | 16.18 |
| `predictions.severityHead.class` | "0" | "1-22" | "1-22" | "1-22" | "1-22" | "23-32" | "23-32" |
| `predictions.totalSource.modelHeads.syntax` | 0.0 | 11.6 | 15.3 | 15.4 | 19.2 | 27.6 | 30.2 |
| `predictions.totalSource.modelHeads.syntax_left` | 0.0 | 8.5 | 11.84 | 11.85 | 14.6 | 19.3 | 22.0 |
| `predictions.totalSource.modelHeads.syntax_right` | 0.0 | 3.5 | 4.33 | 4.33 | 5.4 | 7.08 | 9.0 |

## Today's readers on a 6.2.0 result

The code of the images live on 2026-12-25, run offline on results like these, except where noted. **Deployment order: the viewer, study-service and the chat must all be changed and live before 6.2.0 is deployed.**

| Reader | Today | Needed |
|---|---|---|
| study-service (`6315a28e32c2`) | "not assessed": 6.2.0 is not declared | An own 6.2.0 entry (elements, capabilities, sample). `_syntax_call` in `report_elements/producers.py` refuses 6.2.0: it expects `total == round(left + right, 1)`, and its sentence gives the cut-off 16.18 beside the number. It needs its own producer (`modelSum` against the cut-offs, `value` against 23 and 33), or the stored sentence |
| Chat (`ec3dd0a5dfc5`) | Number and call right: "SYNTAX 23 (flagged for SYNTAX ≥ 23, to verify); left 16.8, right 6.2", in the list of problems | `syntax_screening.note` adds "(model cut-off 16.18)": leave it out for 6.2.0. Prints "23", not "23.0" |
| Viewer, AI Predictions list and CSV (`extensions/pacs-ai-shell/src/routes/AiPredictions/keyResults.ts:140-155`; run by the reviewer of #924) | **Wrong number.** It prints the model's own sum for a negative result shown from 16.2 to 22.9 and an intermediate one shown from 26.4 to 32.9: "12.00 · negative" for 17.1, "20.00 · flagged for SYNTAX ≥ 23" for 26.7 | When `predictions.syntax.modelSum` is present, print `syntax.value` with one decimal. Check with the seven samples |
| Chat, other texts | `findings_text.py:592-600` says that the model underestimates high scores; `patient_result.py:107-143` compares the numbers of two versions: the same angiogram, 16.2 with 6.1.0 and 23.0 with 6.2.0, reads as a progression of 6.8 points | For 6.2.0, results shown from 23 to 32 are 7.9 points above the reference on average: say "a screening result, to verify". Do not compare a 6.2.0 score with one of an earlier version: other scale. Compare `modelSum` with the earlier left + right |

## Three full stored results

### Negative (model's sum 16.17)

```json
{
 "predictions": {
  "syntax": {
   "value": 22.9,
   "unit": "points",
   "band": "Low (under 23)",
   "bandIndex": 1,
   "numberCategory": "Low (1-22)",
   "numberCategoryIndex": 1,
   "modelSum": 16.17
  },
  "territory": {
   "left": 16.8,
   "right": 6.1,
   "unit": "points",
   "modelLeft": 11.84,
   "modelRight": 4.33
  },
  "severityHead": {
   "class": "1-22",
   "probabilities": {
    "0": 0.03,
    "1-22": 0.77,
    "23-32": 0.15,
    ">=33": 0.05
   }
  },
  "intermediateToHigh": {
   "positive": false,
   "threshold": 16.18,
   "note": "Rule-out use. High NPV at modest PPV; a positive result is not confirmatory."
  },
  "screening": {
   "call": "negative",
   "cutoffs": {
    "intermediate_or_higher": 16.18,
    "high": 26.38
   },
   "basis": "The model's own left + right (syntax.modelSum), before scaling and rounding. The cut-offs are on that scale and were chosen on the validation set. syntax.value is the same sum scaled so that they fall at 23 and 33, so its category (syntax.band) always agrees with the call; under 0.5 the band is \"Zero\" and the call negative. \"Zero\" is the category of the number: it does not mean that there is no lesion."
  },
  "totalSource": {
   "method": "left + right, scaled to the screening cut-offs",
   "note": "The total shown is modelSum, the model's left + right, scaled by straight lines: 0 stays 0, 16.18 becomes 23, 26.38 becomes 33, and 6.62 is added above. left and right are multiplied by one factor so that they add up to it; modelLeft and modelRight are the model's own. modelHeads.syntax is the total the network predicts separately: it decides nothing.",
   "modelHeads": {
    "syntax": 15.3,
    "syntax_left": 11.84,
    "syntax_right": 4.33
   }
  }
 },
 "diagnosis": "DeepCORO-SYNTAX (modified SYNTAX score): SYNTAX score under 23. Estimated score: 22.9 (left 16.8 + right 6.1). On the test set, 6 of 400 results under 23 had a reference score of 23 or more.",
 "modelRecommendations": {
  "en": "<strong>SYNTAX score under 23. Estimated score: 22.9 (left 16.8 + right 6.1).</strong> The model's value here is rule-out: negative predictive value was 0.99 and 0.97 in the two held-out cohorts. Confirm against the images; a result just under 23 deserves a closer look.",
  "fr": "<strong>Score SYNTAX inférieur à 23. Score estimé : 22,9 (gauche 16,8 + droite 6,1).</strong> Utile pour l'exclusion : valeur prédictive négative de 0,99 et 0,97 dans les deux cohortes de test. Confirmer sur les images ; un résultat juste sous 23 mérite un examen attentif.",
  "presentable": null
 }
}
```

### 23 or more (model's sum 20.0)

```json
{
 "predictions": {
  "syntax": {
   "value": 26.7,
   "unit": "points",
   "band": "Intermediate (23–32), flagged by the model, to verify",
   "bandIndex": 2,
   "numberCategory": "Intermediate (23-32)",
   "numberCategoryIndex": 2,
   "modelSum": 20.0
  },
  "territory": {
   "left": 19.5,
   "right": 7.2,
   "unit": "points",
   "modelLeft": 14.6,
   "modelRight": 5.4
  },
  "severityHead": {
   "class": "1-22",
   "probabilities": {
    "0": 0.02,
    "1-22": 0.58,
    "23-32": 0.29,
    ">=33": 0.11
   }
  },
  "intermediateToHigh": {
   "positive": true,
   "threshold": 16.18,
   "note": "Rule-out use. High NPV at modest PPV; a positive result is not confirmatory."
  },
  "screening": {
   "call": "intermediate_or_higher",
   "cutoffs": {
    "intermediate_or_higher": 16.18,
    "high": 26.38
   },
   "basis": "The model's own left + right (syntax.modelSum), before scaling and rounding. The cut-offs are on that scale and were chosen on the validation set. syntax.value is the same sum scaled so that they fall at 23 and 33, so its category (syntax.band) always agrees with the call; under 0.5 the band is \"Zero\" and the call negative. \"Zero\" is the category of the number: it does not mean that there is no lesion."
  },
  "totalSource": {
   "method": "left + right, scaled to the screening cut-offs",
   "note": "The total shown is modelSum, the model's left + right, scaled by straight lines: 0 stays 0, 16.18 becomes 23, 26.38 becomes 33, and 6.62 is added above. left and right are multiplied by one factor so that they add up to it; modelLeft and modelRight are the model's own. modelHeads.syntax is the total the network predicts separately: it decides nothing.",
   "modelHeads": {
    "syntax": 19.2,
    "syntax_left": 14.6,
    "syntax_right": 5.4
   }
  }
 },
 "diagnosis": "DeepCORO-SYNTAX (modified SYNTAX score): SYNTAX score 23 or more (flagged by the model, to verify). Estimated score: 26.7 (left 19.5 + right 7.2). On the test set, 7 of 10 results from 23 to 32 had a reference score below 23.",
 "modelRecommendations": {
  "en": "<strong>SYNTAX score 23 or more (flagged by the model, to verify). Estimated score: 26.7 (left 19.5 + right 7.2).</strong> On the test set, 7 of 10 results from 23 to 32 had a reference score below 23. Confirm against the images before any decision; if confirmed, refer to the Heart Team.",
  "fr": "<strong>Score SYNTAX de 23 ou plus (signalé par le modèle, à vérifier). Score estimé : 26,7 (gauche 19,5 + droite 7,2).</strong> Dans le test, parmi les résultats de 23 à 32, 7 sur 10 avaient une référence sous 23. Confirmer sur les images avant toute décision ; si confirmé, référer à l'équipe cardiaque.",
  "presentable": null
 }
}
```

### 33 or more (model's sum 31.0)

```json
{
 "predictions": {
  "syntax": {
   "value": 37.6,
   "unit": "points",
   "band": "High (33 or more), flagged by the model, to verify",
   "bandIndex": 3,
   "numberCategory": "High (>=33)",
   "numberCategoryIndex": 3,
   "modelSum": 31.0
  },
  "territory": {
   "left": 26.7,
   "right": 10.9,
   "unit": "points",
   "modelLeft": 22.0,
   "modelRight": 9.0
  },
  "severityHead": {
   "class": "23-32",
   "probabilities": {
    "0": 0.01,
    "1-22": 0.29,
    "23-32": 0.4,
    ">=33": 0.3
   }
  },
  "intermediateToHigh": {
   "positive": true,
   "threshold": 16.18,
   "note": "Rule-out use. High NPV at modest PPV; a positive result is not confirmatory."
  },
  "screening": {
   "call": "high",
   "cutoffs": {
    "intermediate_or_higher": 16.18,
    "high": 26.38
   },
   "basis": "The model's own left + right (syntax.modelSum), before scaling and rounding. The cut-offs are on that scale and were chosen on the validation set. syntax.value is the same sum scaled so that they fall at 23 and 33, so its category (syntax.band) always agrees with the call; under 0.5 the band is \"Zero\" and the call negative. \"Zero\" is the category of the number: it does not mean that there is no lesion."
  },
  "totalSource": {
   "method": "left + right, scaled to the screening cut-offs",
   "note": "The total shown is modelSum, the model's left + right, scaled by straight lines: 0 stays 0, 16.18 becomes 23, 26.38 becomes 33, and 6.62 is added above. left and right are multiplied by one factor so that they add up to it; modelLeft and modelRight are the model's own. modelHeads.syntax is the total the network predicts separately: it decides nothing.",
   "modelHeads": {
    "syntax": 30.2,
    "syntax_left": 22.0,
    "syntax_right": 9.0
   }
  }
 },
 "diagnosis": "DeepCORO-SYNTAX (modified SYNTAX score): SYNTAX score 33 or more (flagged by the model, to verify). Estimated score: 37.6 (left 26.7 + right 10.9). On the test set, half of the results of 33 or more had a reference score below 33.",
 "modelRecommendations": {
  "en": "<strong>SYNTAX score 33 or more (flagged by the model, to verify). Estimated score: 37.6 (left 26.7 + right 10.9).</strong> On the test set, half of the results of 33 or more had a reference score below 33. Confirm against the images before any decision; if confirmed, refer to the Heart Team.",
  "fr": "<strong>Score SYNTAX de 33 ou plus (signalé par le modèle, à vérifier). Score estimé : 37,6 (gauche 26,7 + droite 10,9).</strong> Dans le test, parmi les résultats de 33 ou plus, la moitié avaient une référence sous 33. Confirmer sur les images avant toute décision ; si confirmé, référer à l'équipe cardiaque.",
  "presentable": null
 }
}
```
