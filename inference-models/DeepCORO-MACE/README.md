# DeepCORO-MACE

Research-only PACS.AI inference service for the gated
[`heartwise/deepcoro_clip_mace`](https://huggingface.co/heartwise/deepcoro_clip_mace)
checkpoint. It processes up to three coronary angiography videos and returns a one-year risk group
(low, intermediate, high) and nine one-year outcome scores.

> **Not for clinical use.** The scores are not calibrated absolute risks or diagnoses. The cut-offs of
> the groups were chosen and measured on the same validation exams. No regulatory clearance.

## Outputs

`predictions.riskScore` is the combined score, computed in `risk_score.py` from three probabilities as
the JSON stores them (3 decimals):

`value = round(1 - (1 - urgentRevascularization) * (1 - nonFatalMyocardialInfarction) * (1 - completeCoronaryOcclusion), 3)`

| Group | Combined score | Validation exams with an event | Shown |
|---|---|---|---|
| Low risk | below 0.22 | 16 of 152 (11%, 95% CI 7-16%) | NPV 89% |
| Intermediate risk | 0.22 to below 0.52 | 29 of 62 (47%, 95% CI 35-59%) | 47% |
| High risk | 0.52 or more | 30 of 48 (62%, 95% CI 48-75%) | PPV 62% |

Event: urgent revascularization, non-fatal myocardial infarction or complete coronary occlusion within one
year, 75 of the 262 validation exams (29%). AUROC 0.80 (95% CI 0.75-0.85). At 0.22: sensitivity 79%,
specificity 73%, PPV 54%, NPV 89%. At 0.52: sensitivity 40%, specificity 90%, PPV 62%, NPV 79%.

Limits: the cut-offs were chosen on the same 262 exams (0.22 best balance, 0.52 90% specificity), with no
independent test. Patients without a readmission date were left out of the cohort, so event rates are
probably higher than in everyday patients.

The report shows the group first, then four experimental subscores with their validation AUROC and exams with
the event: urgent revascularization 0.77 (61), non-fatal myocardial infarction 0.78 (21), complete coronary
occlusion 0.85 (20), composite MACE 0.69 (105). The five others are in the JSON only: cardiovascular death
0.40 (2), non-fatal stroke 0.33 (4), heart-failure hospitalization 0.51 (32), life-threatening arrhythmia
0.52 (5), cardiogenic shock 0.57 (12).

The API supports `HTML` and `JSON`. The report is in English, or in French with `?language=fr` on
`/inference/render-report`. JSON keeps the nine scores under `primary` and `exploratory`, each with its
threshold and `aboveResearchThreshold` flag. A result stored by 1.0.x has no `riskScore`: compute it with the
rule above. The model starts on the whole exam.

## Pinned artifact and architecture

- Hugging Face repository: `heartwise/deepcoro_clip_mace`
- Revision: `7be030d1c7b62e41f45a4dd35adff9dae21d884f`
- Checkpoint: `11zt0zl5_20250723-162407/models/best_model_epoch_18.pt`
- State-dict key: `linear_probing`
- Architecture: MViT video encoder plus multiple-instance linear probing
- Input: 3 videos, 16 frames, stride 1, resize 224
- Pooling: CLS token, 512-dimensional embeddings, 8 attention heads

`models/config.json` records the effective constructor values and normalization statistics. Model
loading is strict so a head or architecture mismatch fails startup instead of silently serving a
partially initialized model.

## Build

The repository is gated. Official images are built after merge by the protected release workflow (see
`docs/model-image-release.md`). For a local candidate build, which supplies the release build arguments
from `data/model_info.json`:

```bash
python3 scripts/release-model.py inference-models/DeepCORO-MACE \
  --image-repository heartwisehub/pacs-ai-deepcoro-mace \
  --hf-token-file /secure/path/hf_token
```

A plain `docker build` without the `PACS_AI_MODEL_*` / `PACS_AI_WEIGHTS_*` build arguments fails at the
weights download by design. `Dockerfile.local` builds from a checkpoint already on disk, verifies its
SHA-256 and carries the `local` release-channel label. It is for development only.

From the backend root, the standard deployment helper can build, push, and register the model:

```bash
DEFAULT_OUTPUT_MODE=HTML ./scripts/deploy-model.sh inference-models/DeepCORO-MACE
```

The token and downloaded checkpoint are excluded from the Docker build context and Git.

## Validation before deployment

1. Run the unit and documentation-contract tests.
2. Build the image and confirm the checkpoint loads strictly.
3. Confirm `/inference/model-info` and `/inference/model-facts` respond.
4. Run a representative XA study end to end and have the research team reconcile the outputs
   against the reference inference pipeline before production registration.

## Report of a stored result

`POST /inference/render-report` with `{"result": <data of a JSON-mode predict response>}` returns
`{"htmlBase64", "modelVersion"}`: the same HTML document HTML-mode predict returns for that prediction.
It runs on the CPU, does not load the model, and does not count as model activity.
`GET /inference/model-info` advertises it as `capabilities.renderReport: true`.

Nothing stored is copied into the page. The stored numbers are checked (type, finite, range, decimals),
then `CustomPredictionService.report_html` looks for a raw model output whose JSON output, regenerated
by the predict code, is the stored result, and renders the report from it. A result whose values or
text are not what this model writes for those numbers (an edited recommendation, another risk group) is
refused with 422 (`INVALID_RESULT`); a body over 64 KB is refused with 413. `?language=fr` gives the report
in French; `en`, another value or none gives it in English.

A result without `riskScore` was stored by 1.0.x. It is checked the same way, against the sentences those
versions wrote (`report_v1.py`), and gets the 1.1.0 report. The reverse does not hold: a 1.0.x container
refuses a result stored by 1.1.0 with 422, because of the added key and the new sentences.

## Changelog

- 1.1.0: combined risk score with three groups at the top of the report, with what happened to the validation
  exams of the same group; experimental subscores without the yes/no at 0.5; five scores leave the report. New
  key `predictions.riskScore`, new sentences in `diagnosis` and `modelRecommendations`; every other key and value
  is unchanged. `?language=en|fr` on `/inference/render-report`; without it the report is now in English only
  (it was in English and French). Results stored by 1.0.x get the new report. Same weights, preprocessing and
  nine scores.
- 1.0.6: security patch: a request is refused (HTTP 500, `PROCESSING_ERROR`) before any pixel decode when an
  instance declares more than 4096 rows or columns, more than 2048 frames or more than 256 MiB of decoded pixel
  data, or when its Deflated datasets inflate past 272 MiB. pydicom allocated the declared frame first, so a
  small RLE instance could claim gigabytes. Decoded pixels are no longer cached on the datasets. Same weights,
  preprocessing, thresholds and report for instances within those limits.
- 1.0.5: release-only patch bump so the existing 1.0.4 Docker tag is not overwritten and this artifact can be published through the protected catalog-ingestion pipeline. No change to weights, preprocessing, predictions, thresholds or reports.
- 1.0.4: security patch: PyTorch 2.13.0 (CUDA 12.6 build), torchvision 0.28.0, closing the open Dependabot
  PyTorch advisories (incl. critical GHSA-53q9-r3pm-6pq6 and high GHSA-63cw-57p8-fm3p). Unpinned Python
  dependencies are now pinned to the versions of the previous image. Same weights, preprocessing, thresholds
  and report; predictions checked against the previous image on synthetic and real XA studies.
- 1.0.3: adds `POST /inference/render-report` and `capabilities.renderReport` in model-info.
  No change to the model, weights, preprocessing, predictions or live report; the version is
  bumped because an image of 1.0.2 is already published.

## License

Copyright (c) 2024-2026 HeartWise-AI. The code of this folder and the model weights are licensed under
[CC BY-NC 4.0](../../LICENSES/CC-BY-NC-4.0.txt): non-commercial use with attribution. Commercial use requires written
permission from HeartWise-AI. How to attribute, earlier versions and third-party parts: [NOTICE.md](../../NOTICE.md).
