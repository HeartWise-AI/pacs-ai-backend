# DeepCORO-SYNTAX

Automated estimation of a modified SYNTAX score from a complete multi-view coronary angiography
study. Fine-tuned from DeepCORO-CLIP; same architecture family as `CathEF-CLIP`, which this
service is derived from.

> **Under peer review — not for clinical use.** EuroIntervention EIJ-D-26-00383; these results
> are not yet peer-reviewed. No regulatory clearance.

## Outputs

| Head | Type | Meaning |
|---|---|---|
| `syntax` | regression | Global modified SYNTAX score, points. Since 6.0.7 not the total shown, see below |
| `syntax_left` / `syntax_right` | regression | Territory scores, points |
| `syntax_category` | 4-class | zero / 1-22 / 23-32 / >=33 |
| `syntax_left_category` / `syntax_right_category` | 4- and 3-class | Territory severity |

**The total shown is left + right** (since 6.0.7). The three regression heads are trained separately, so the `syntax` head
is not the sum of the other two. `predictions.syntax` (value and category) is `syntax_left + syntax_right`, each clamped at
zero, summed unrounded and rounded once to one decimal. When the two rounded territories miss that total by 0.1, one of
them moves by 0.1, so the printed numbers always add up. The category is read from that rounded total, the number shown: a
sum of 22.94 is 22.9 and low, 22.96 is 23.0 and intermediate. `predictions.totalSource.modelHeads` keeps the three unrounded
head values. The >=23 screening call is positive when the `syntax` head **or** the unrounded sum reaches the threshold: the
threshold was selected on the head, and a total of 23 or more must not read as below it. Each text that gives the call gives
the cut-off, and the reason when the total shown does not explain it: the cut-off is below 23, only the separate total
reaches it (that value is then shown), or the sum was under it before rounding.

A regression head that is missing or not finite fails the prediction (500 `PROCESSING_ERROR`); it is never counted as 0. The
network gives both territory scores whatever was sent, and nothing in the request says which arteries were filmed: if only
one was, the other score has no basis and neither has the total. The report says this under the sum, and that the sum has not
been evaluated against the reference score.

The operating threshold for SYNTAX >=23 on the continuous head is **16.98** (`16.979706`),
selected once on the merged validation partition and held fixed for both held-out cohorts — it
is not tuned on test data. It lives in `models/class_mapping.json`.

## Performance

These figures are for the `syntax` head. **The sum of the territories has not been evaluated**: the published test results
hold no territory metrics and no per-study predictions. In the reference scorer (`scoring/score_syntax_v4.py`, last lines of
`score_label`) the global score is right + left + the number of segments with diffuse disease, so the sum leaves those points
out and can be expected to read lower than the reference in diffuse disease.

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
- HTML and JSON output report the continuous score, both territory scores, the severity band and
  the >=23 decision, with the rule-out framing and the modified-reference-standard caveat on the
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
text are not what this model version, or 6.0.0 to 6.0.6, writes for those numbers (an edited recommendation, a result
of another model version with other thresholds) is refused with 422 (`INVALID_RESULT`); a body over
64 KB is refused with 413.

## Changelog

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
