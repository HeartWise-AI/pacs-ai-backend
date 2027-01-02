# DeepCORO-SYNTAX

Automated estimation of a modified SYNTAX score from a complete multi-view coronary angiography
study. Fine-tuned from DeepCORO-CLIP; same architecture family as `CathEF-CLIP`, which this
service is derived from.

> **Under peer review — not for clinical use.** EuroIntervention EIJ-D-26-00383; these results
> are not yet peer-reviewed. No regulatory clearance.

## Outputs

| Head | Type | Meaning |
|---|---|---|
| `syntax` | regression | Global modified SYNTAX score, points. Not shown since 6.0.7 |
| `syntax_left` / `syntax_right` | regression | Territory scores, points |
| `syntax_category` | 4-class | zero / 1-22 / 23-32 / >=33 |
| `syntax_left_category` / `syntax_right_category` | 4- and 3-class | Territory severity |

**The screening call decides, and the score shown always agrees with it** (since 6.2.0). The call is read from the model's own
sum, `syntax_left + syntax_right`, each clamped at zero, unrounded. The score shown is that sum `s` scaled so that the model's
screening cut-offs, chosen on the validation set (below), fall at 23 and 33:

| Model's sum `s` (`syntax.modelSum`) | Score shown (`syntax.value`) | `screening.call` | `syntax.band` (`bandIndex`) | French, on the page |
|---|---|---|---|---|
| below 16.18 | `s × 23 / 16.18` | `negative` | Low (under 23) (1), or Zero (0) under 0.5: stored only, never on the page | Faible (moins de 23), also under 0.5 |
| 16.18 to below 26.38 | `23 + (s − 16.18) × 10 / 10.20` | `intermediate_or_higher` | Intermediate (23–32), flagged by the model, to verify (2) | Intermédiaire (23 à 32), signalé par le modèle, à vérifier |
| 26.38 or more | `s + 6.62` | `high` | High (33 or more), flagged by the model, to verify (3) | Élevé (33 ou plus), signalé par le modèle, à vérifier |

- The scale rises strictly and never lowers a value. The score is rounded to one decimal, and never up to 23.0 or 33.0 from below a
  cut-off: 16.17 is shown as 22.9, 16.18 as 23.0.
- `predictions.territory.left` and `right` are the sides shown: both are multiplied by one factor, and add up to `syntax.value`.
- The model's own values, unrounded, are `syntax.modelSum`, `territory.modelLeft` and `territory.modelRight`.
- `predictions.screening` keeps the meaning of 6.1.0: `call`, and `cutoffs` on the scale of `modelSum`.
  `predictions.intermediateToHigh.positive` is true exactly when the call is not `negative`; its `threshold`, 16.18, is on the same
  scale. **Never compare either with `syntax.value`.**
- `syntax.numberCategory` and `numberCategoryIndex` give the category of the score shown in the words of 6.1.0 ("Low (1-22)"). It is
  the category of `band`.
- "Zero" is the stored category of a score under 0.5; the page shows the badge of Low instead. **It does not mean that there is no lesion**: 16 of the 146 such test results had a
  reference above 0, up to 9.5 points. The sentence is that of every negative result: "SYNTAX score under 23. Estimated score: 0.", or
  with one decimal and the two sides from 0.1 to 0.4.
- The diagnosis, the summary and the page give the class first, then the score, then how often such a result was wrong on the test set.
- `predictions.totalSource.method` is `left + right, scaled to the screening cut-offs`. `modelHeads` keeps the three unrounded head
  values. The `syntax` head decides nothing.

Both cut-offs were chosen on the validation partition (n=340); they are in `models/class_mapping.json`
(`screening_left_plus_right`):

- **16.18 for 23**: the sum then flags as many studies (72) as the `syntax` head at its cut-off of 16.98, with the same
  sensitivity (36/43) and specificity (261/297). It is the middle of the gap between the 72nd and 73rd highest sums.
- **26.38 for 33**: the cut-off with the highest Matthews correlation for a reference of 33 or more (13/18, 310/322). **It
  was set on only 18 validation studies** with a reference of 33 or more; the bootstrap 95% interval is 21.5 to 32.5.

A head whose output is missing or not finite (NaN, +inf or -inf) fails the prediction (500 `PROCESSING_ERROR`); it is never counted as 0. The
network gives both territory scores whatever was sent, and nothing in the request says which arteries were filmed: if only
one was, the report cannot be relied on, and says this under the sum.

The threshold of the `syntax` head for SYNTAX >=23, **16.98** (`16.979706`, `threshold_binary_ge23`), was selected once on
the merged validation partition. It is used only to draw results stored by 6.0.0 to 6.0.7.

## Performance

Left + right on the test partition (n=496), which was not used to choose the cut-offs. The decision to have a cut-off for 33,
and to put both on the sum, was taken after test results had been seen.

| Score shown (since 6.2.0) | Both cohorts | CardioSYNTAX (n=369) | MHI (n=127) |
|---|---|---|---|
| MAE (points) | 4.27 | 3.82 | 5.56 |
| Bias (points) | +1.82 | +1.45 | +2.89 |
| Bias, reference 0 / 1-22 / 23-32 / >=33 | +1.4 / +2.9 / +1.0 / -4.1 | +1.5 / +2.0 / +1.6 / -3.7 | +0.7 / +4.5 / +0.2 / -5.0 |
| Bias by result shown: under 23 / 23-32 / >=33 | +0.6 / +7.9 / +4.9 | +0.7 / +6.9 / +4.8 | +0.6 / +8.8 / +5.2 |

The scaling makes the number agree with the call. It does not make it more accurate: the model's own sum is closer to the reference.

| Model's own left + right (`modelSum`) | Both cohorts | CardioSYNTAX (n=369) | MHI (n=127) |
|---|---|---|---|
| MAE (points) | 3.54 | 3.20 | 4.52 |
| Bias (points) | -0.63 | -0.49 | -1.03 |
| Bias, reference 0 / 1-22 / 23-32 / >=33 | +1.0 / -0.6 / -5.1 / -10.7 | +1.0 / -0.9 / -4.7 / -10.3 | +0.5 / 0.0 / -5.9 / -11.7 |

| Screening call, both cohorts | 23 or more | 33 or more |
|---|---|---|
| Sensitivity | 0.89 (47/53; 95% CI 0.80-0.96) | 0.82 (18/22; 0.64-0.96) |
| Specificity | 0.89 (394/443; 0.86-0.92; MHI 84/109) | 0.96 (455/474; 0.94-0.98) |
| Negative predictive value | 0.98 (394/400) | 0.99 (455/459) |
| Positive predictive value | 0.49 (47/96; MHI 15/40) | 0.49 (18/37; MHI 5/10) |

**Of the results from 23 to 32, only 17 of 59 (29%) had a reference of 23 or more** (MHI: 7 of 30): the 0.49 includes the results of
33 or more. Of those 37, 7 had a reference below 23. The report gives the 17 of 59, and a test ties the report, the model facts and
this page to the counts of `models/class_mapping.json`. Another derives all of them from the predictions when `SYNTAX_PREDICTIONS_DIR`
names the folder that holds them (they are not in the repository): run it before each release. CI derives the figures of
`models/class_mapping.json`, for each cohort and for both, from `tests/fixtures/test_set_aggregate.json`: counts and sums over groups,
no row per study (`scripts/tests/test_release_model.py`).

In the reference scorer (`scoring/score_syntax_v4.py`, last lines of `score_label`) the global score is right + left + the
number of segments with diffuse disease. Left + right leaves those points out: 47 of 127 MHI test studies have some, 0.7 point
on average.

The figures below are for the `syntax` head, which is no longer shown.

| | CardioSYNTAX (n=369) | MHI held-out (n=127) |
|---|---|---|
| AUROC (>=23) | 0.97 (95% CI 0.95-0.99) | 0.89 (95% CI 0.79-0.97) |
| Spearman rho | 0.76 (0.71-0.81) | 0.81 (0.71-0.88) |
| ICC(2,1) | 0.86 (0.82-0.89) | 0.79 (0.71-0.86) |
| MAE (points) | 3.21 (2.77-3.64) | 4.47 (3.67-5.30) |
| Bias (points) | -0.35 (-0.87-0.17) | -0.57 (-1.68-0.58) |

This remains a rule-out aid, not a confirmatory test. Across both held-out cohorts, v6 reduced
high-complexity underestimation relative to v5 but retained a -10.2-point bias in the reference
score >=33 group. Prospective and fully external validation remain outstanding.

## What the score is, and is not

The reference standard is a **modified SYNTAX score (16-segment, segment-based)** and is not
interchangeable with a core-laboratory SYNTAX score. It covers 16 of 25 segments (the Ramus and
first obtuse marginal are one segment, not two), never records severe tortuosity, and captures
none of the five total-occlusion sub-modifiers. Every omission is one-directional: the score is
biased **downward**, most in occlusive and multivessel disease. The exact routine ships with the
weights at `scoring/score_syntax_v5.py`.

Other limits that bear on deployment: no fully external validation; proportional bias persists at
high complexity; no segment-level attribution; untested in grafted anatomy.

## Weights

`download_model.py` pulls `heartwise/deepcoro_clip_cardiosyntax`. The repository metadata is
public, but weight and configuration downloads require an approved Hugging Face account
and its access token (the repository uses manual gating):

```bash
python download_model.py --token-file /path/to/hf_token.txt
```

The service pins Hugging Face revision
`1ffb38cfc10fa10c4b60f44746063feb860eeba0` and downloads only
`v6_20260929-203527/models/best_model_epoch_19.pt`. The expected checkpoint SHA-256 is
`856f5d6523c25a45c62886bf6cd1d351297821f60c3465a20b962aa46fa08ec0`; the build fails if
the downloaded bytes do not match it. Older v5 and `rxt2fz27` artifacts remain in the repository
for provenance but are not downloaded into this image.

## Training provenance

The v6 candidate is run `20260929-203527`, best epoch 19 of 30. It uses the same patient-level
split, modified 16-segment reference standard, architecture, preprocessing, and normalization as
v5, with batch size one and two gradient-accumulation steps. Its pinned training configuration is
[`v6_20260929-203527/config.yaml`](https://huggingface.co/heartwise/deepcoro_clip_cardiosyntax/blob/1ffb38cfc10fa10c4b60f44746063feb860eeba0/v6_20260929-203527/config.yaml).

- `dataset_mean`: `[110.4954833984375, 110.4954833984375, 110.4954833984375]`
- `dataset_std`: `[37.805782318115234, 37.805782318115234, 37.805782318115234]`

These values replace the copied CathEF statistics. The v6 configuration specifies ten videos,
16 frames, stride two, resize 224, and all six head dimensions and class orders used here. The
validation operating threshold is `16.979706`. Hugging Face's held-out comparison reports
that v6 uses the same keys and tensor shapes as v5 and loads in this service unchanged. It also
records only one training seed; v6 remains a release candidate until the deployment acceptance
work in issue #357 is complete.

The YAML records `num_attention_heads: 24`, but the tracked training and inference
[constructors](https://github.com/HeartWise-AI/DeepCORO_CLIP/blob/ddefcce38c89f1e3d3c6eae2b21a66e767add4c3/projects/linear_probing_project.py#L439-L446)
do not pass that field. They use the MIL class
[default of eight heads](https://github.com/HeartWise-AI/DeepCORO_CLIP/blob/ddefcce38c89f1e3d3c6eae2b21a66e767add4c3/models/multi_instance_linear_probing.py#L104-L115).
These links pin the latest project-file revision preceding the training run. The bundle
does not record the experiment working-tree commit, so this establishes the tracked code
path, not whether the experiment had uncommitted changes. Strict checkpoint loading alone
cannot verify the attention head count because it does not change parameter shapes.

## Status of this service

`logic.py` has been adapted from CathEF-CLIP and the model configuration is verified against the
checkpoint:

- `MultiInstanceLinearProbing` loads the v6 checkpoint **strictly** — 31 tensors, no missing or
  unexpected keys — and a forward pass returns all six heads with the expected shapes
  (`syntax` 1, `syntax_left` 1, `syntax_right` 1, `syntax_category` 4, `syntax_left_category` 4,
  `syntax_right_category` 3).
- `_postprocess` returns every head: continuous scores clamped at zero, severity heads softmaxed
  with an argmax class.
- Every series sent is scored; `additionalMetadata` is ignored (`supportedAdditionalMetadata: []`).
  SYNTAX is a whole-study score: dropping the right coronary acquisitions would remove the evidence
  for the right-territory head.
- Study assembly uses `num_videos` from `models/config.json` (**10**, not CathEF's 4).
- HTML and JSON output report the continuous score, both territory scores, the screening
  call, with the rule-out framing and the modified-reference-standard caveat on the
  report itself.

Two configuration values were wrong when this was first drafted and are worth recording, because
both would have loaded silently as a differently-shaped model:

| Value | CathEF default | Correct for this checkpoint |
|---|---|---|
| `attention_hidden` | 128 | **512** |
| `num_attention_heads` | 8 | **8** — the tracked training constructor uses the class default, ignoring the YAML value of 24; see Training provenance |

### Candidate release process

Build and publish `heartwisehub/pacs-ai-deepcoro-syntax:6.0.0` as a candidate without replacing
the active v5 deployment. Record the pushed Docker digest, run a representative DICOM smoke test,
and reconcile its prediction with an independently reproduced v6 result. The first Web/staging
v5-to-v6 transition is reserved for the managed-upgrade acceptance test; ICM follows only after
that drain, validation, history-preservation, and rollback workflow succeeds.

## Report of a stored result

`POST /inference/render-report` with `{"result": <data of a JSON-mode predict response>}` returns
`{"htmlBase64", "modelVersion"}`: the same HTML document HTML-mode predict returns for that prediction.
It runs on the CPU, does not load the model, and does not count as model activity.
`GET /inference/model-info` advertises it as `capabilities.renderReport: true`.

Nothing stored is copied into the page. The stored numbers are checked (type, finite, range, decimals),
then `CustomPredictionService.report_html` looks for a raw model output whose JSON output, regenerated
by the predict code, is the stored result, and renders the report from it. A result whose values or
text are not what this model version, or 6.0.0 to 6.1.0, writes for those numbers (an edited recommendation, a result
of another model version with other thresholds) is refused with 422 (`INVALID_RESULT`); a body over
64 KB is refused with 413.

## Changelog

- 6.2.0: **Deployment order: the viewer, study-service and the chat must all read 6.2.0 before this version is deployed**
  (`docs/deepcoro-syntax-6.2.0-contract.md` of the repository). The viewer would print the model's unscaled sum in its list; study-service would say "not
  assessed"; the chat would compare an older, unscaled score with a scaled one as a progression, and print the cut-off 16.18 beside the
  scaled score.
  **The score shown is scaled so that it always agrees with the screening call**: 6.1.0 could show 22.9 beside "flagged for
  SYNTAX ≥ 23". A flagged result now shows at least 23.0 (33.0 for the second cut-off), a negative one at most 22.9. **`syntax.value`,
  `territory.left` and `territory.right` change meaning**: they are on the scale shown. New: `syntax.modelSum`, `territory.modelLeft`,
  `territory.modelRight`, the model's own values. `syntax.band` is the category of the score shown; `bandIndex` keeps its ranks. The
  report gives the class first ("SYNTAX score 23 or more (flagged by the model, to verify). Estimated score: 24.0 ..."). The call, its cut-offs,
  their performance (16.18 was matched to the earlier cut-off of 16.98; 26.38 has the highest Matthews correlation, on 18 validation studies), the weights and the outputs of the network do not change. The score shown is further from the reference
  than the model's sum (MAE 4.27 against 3.54 points on the test set). Results stored by 6.0.0 to 6.1.0 keep their numbers and their
  page, byte for byte. Versions before 6.2.0 refuse results stored by 6.2.0.
  An output of the network that is not finite, -inf included, fails the prediction: -inf was read as a score of 0 before.
- 6.1.0: the word beside the number is a screening call on left + right (negative for SYNTAX ≥ 23; flagged for ≥ 23 from
  16.18; flagged for ≥ 33 from 26.38; to verify), no longer the usual category of the number: the report could show "Low (1-22)"
  beside a positive screen. New `predictions.screening` (`call`, `cutoffs`, `basis`). **`syntax.band` and `bandIndex` change
  meaning**: they hold the call. The usual category is in the new `syntax.numberCategory` and `numberCategoryIndex`. The number
  is still left + right. The screen is now on left + right only (16.18), no longer also on the network's separate total (16.98).
  The report gives the performance of each cut-off and says that the number underestimates high scores. The weights do not
  change. Results stored by 6.0.0 to 6.0.7 keep their numbers and their page, byte for byte. Versions before 6.1.0 refuse
  results stored by 6.1.0. There is no 6.0.8.
- 6.0.7: the total is the sum of the two territory scores, and the category is that of the sum. It was a separate output of
  the network, so a report could show 1.4 and 0.9 with a total of 2.8. The report has a line "Total = left + right"
  ("Total = gauche + droite"), and the JSON a new `predictions.totalSource`. **Scores and categories change** for new
  results. Weights and threshold do not; the screening call now also counts the sum, and is written as "Screening for a
  score of 23 or more: positive (cut-off 16.98, ...)" with its reason. The category is read from the total as
  shown, so 23.0 is never "low" (it could be up to 6.0.6). A missing or non-finite score fails the prediction. Results stored by 6.0.0 to 6.0.6 keep
  their total and the page 6.0.6 drew for them, byte for byte. Versions before 6.0.7 refuse results stored by 6.0.7.
- 6.0.6: `/inference/render-report` takes an optional `language` query parameter: `fr` gives the report in French; `en`, any other value or none gives the English report as before. HTML-mode predict and the JSON output are unchanged. No change to weights, thresholds or calls.
- 6.0.5: the summary paragraph (`modelRecommendations`, and the paragraph under the badge) states the category of the
  score ("In the low category.") and no longer mentions the operating threshold. It used to say "Above the
  intermediate-to-high operating threshold" for a low score of 17 to 22.9.
  `render-report` still accepts results stored by 6.0.0 to 6.0.4, with their exact text, and draws them with the
  current paragraph. Versions before 6.0.5 refuse results stored by 6.0.5. No change to weights, thresholds, scores or
  `predictions`.
- 6.0.4: the badge of the HTML report is the category of the score (`Zero`, `Low (1-22)`, `Intermediate (23-32)`,
  `High (>=33)`). It used to read "Intermediate-to-high (>=23)" for every score at or above the 16.98-point screening
  threshold, so a score of 17 to 22.9 was labelled both that and "Low (1-22)". The screening threshold is now a
  separate line, and the badge is orange for a low score at or above it. The JSON output is unchanged, so
  `render-report` also draws results stored by 6.0.2 and 6.0.3 with the new badge. No change to weights, thresholds or
  scores. This is also the first version number to include changes merged after 6.0.3 was published: caller labels in
  `additionalMetadata` no longer select series (#700), the model lifecycle routes require
  `PACS_AI_MODEL_CONTROL_TOKEN` (#675), bounded pixel decoding (#714), and deflated DICOM is refused and AVIs go to a
  private temporary directory (#747, #748).
- 6.0.3: release-only patch bump so the existing 6.0.2 Docker tag is not overwritten and this artifact can be published through the protected catalog-ingestion pipeline. No change to weights, preprocessing, predictions, thresholds or reports.
- 6.0.2: security patch: PyTorch 2.13.0 (CUDA 12.6 build), torchvision 0.28.0, closing the open Dependabot
  PyTorch advisories (incl. critical GHSA-53q9-r3pm-6pq6 and high GHSA-63cw-57p8-fm3p). Unpinned Python
  dependencies are now pinned to the versions of the previous image. Same weights, preprocessing, thresholds
  and report; predictions checked against the previous image on synthetic and real XA studies.
- 6.0.1: includes `POST /inference/render-report` and `capabilities.renderReport` in model-info
  (no image of 6.0.1 was published before this was added). The endpoint does not change the
  model, weights, preprocessing, predictions or live report.

## License

Copyright (c) 2024-2026 HeartWise-AI. The code of this folder and the model weights are licensed under
[CC BY-NC 4.0](../../LICENSES/CC-BY-NC-4.0.txt): non-commercial use with attribution. Commercial use requires written
permission from HeartWise-AI. How to attribute, earlier versions and third-party parts: [NOTICE.md](../../NOTICE.md).
