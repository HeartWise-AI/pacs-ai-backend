# Upstream model inputs (a model that reads other models' stored results)

Status: published, 2026-12-19 (implemented in api-pacs, the viewer and VENTRIC-AI angiogram 1.2.1; live on
MHI). First user: VENTRIC-AI angiogram. Code: `api-pacs/module/inference/infrastructure/service/upstream_inputs.go`,
`inference-models/VentricAI/angiogram/upstream.py`, viewer `extensions/pacs-ai-inference/src/upstreamInputs/`.

Some models need values that other PACS-AI models already computed for the same study. VENTRIC-AI
angiogram reads, from the study's XA results:

| Role   | Accepted modelId (artifactModelId) | Form fields it fills |
|--------|------------------------------------|----------------------|
| cathef | `CathEF_CLIP`                      | `ai_lvef_pct` |
| deeprv | `DeepRV_CLIP`                      | `ai_rv_abnormal_prob` |
| jepa   | `DeepCORO_JEPA`                    | `ai_stenosis_burden`, `ai_calcif_burden`, `ai_occlusion_any`, `ai_thrombus_any` |

The model, not the platform, turns a result into values: the definitions are model-specific (VENTRIC-AI
uses different segment lists and thresholds for its AKI and MACE/HF models). The platform only lets the
user choose the runs and hands the stored results to the model.

## 1. Model declares it (`data/model_info.json`)

```json
"upstreamInputs": {
  "modality": "XA",
  "roles": [
    {"role": "cathef", "modelIds": ["CathEF_CLIP"], "label": "CathEF-CLIP", "fields": ["ai_lvef_pct"]},
    {"role": "deeprv", "modelIds": ["DeepRV_CLIP"], "label": "DeepRV-CLIP", "fields": ["ai_rv_abnormal_prob"]},
    {"role": "jepa", "modelIds": ["DeepCORO_JEPA"], "label": "DeepCORO-JEPA",
     "fields": ["ai_stenosis_burden", "ai_calcif_burden", "ai_occlusion_any", "ai_thrombus_any"]}
  ]
}
```

`modelIds` is the whitelist. `fields` are ids from `supportedAdditionalMetadata`.

Optional keys on each `supportedAdditionalMetadata` entry (VENTRIC-AI 1.1.0/1.2.0+; viewers that do not know
them show `name` as before):

| Key | Meaning |
|-----|---------|
| `label`, `unit` | Short label and unit shown instead of `name` (e.g. `eGFR`, `mL/min/1.73 m²`) |
| `group`, `groupLabel` | Section of the form (`clinical` / `ai`, "Clinical" / "AI angiography") |
| `options` | Yes/No choice for a 0/1 field: `[{"value": 1, "label": "Yes"}, {"value": 0, "label": "No"}]` |

## 2. Viewer (pre-inference form)

When the selected model has `upstreamInputs`:

1. From `GET /v1/inference/worklist/studies/{uid}/latest-results`, list per role the **completed** runs of
   this study whose `artifactModelId` is in the role's `modelIds` (the `runs` history of each entry). Show
   them only for the declared `modality` (XA).
2. Show an "AI inputs from this study" block above the AI fields: one picker per role (label, version,
   completion time), **default = newest completed run**. No run: "Not available" (the field stays blank
   and is scored as missing; a later version may offer "Run it").
3. On open and on every picker change, call **derive-inputs** (section 3) with the chosen job ids and
   pre-fill the role's fields with `fields[id].value`, marked "from <label> <version>". When the field has
   `display` (`{en, fr}`, e.g. "Yes (probability 0.63)", "17 segments: 3 severe, 1 flagged by the model (to verify); sum 3.6"), the
   chip shows that text. A field whose `sameForAllModels` is false shows `columns` (AKI / MACE-HF values)
   as a hint.
4. The user may type over a pre-filled value; a typed value wins. Keep track: send a field only when the
   user typed it. Pre-filled values are **not** sent as form values (the model recomputes them from the
   results, per outcome model).
5. On Run, add `"upstreamRuns": {"<role>": "<studyServiceJobId>", ...}` to `additionalMetadata` (only roles
   with a chosen run).

## 3. api-pacs

- `POST /v1/inference/worklist/studies/{studyInstanceUID}/models/{modelId}/derive-inputs`
  body `{"upstreamRuns": {"cathef": "<jobId>", ...}}` →
  `{"fields": {"ai_lvef_pct": {"value": 54.2, "columns": {...}, "source": "cathef", "sameForAllModels": true,
    "display": {"en": "54.2 %", "fr": "54.2 %"}}, ...}, "sources": {...}, "warnings": [...], "counts": {...}}`
  (the container's `/inference/derive-inputs` answer, passed through unchanged). The preview only uses a
  container that is already running: a sleeping model answers 503 (wake it through the wake route), and a
  model without `upstreamInputs` answers 400. At most 8 roles and 128-character job ids.
- Every route that reads a study's results (latest results, job result and report, processing-run
  detail, result and report, run history, run labels, study media, prediction history, derive-inputs,
  predict's resolution) first checks that the signed-in user may read them (`UploadResultVisibility`): a
  study the tenant only has as a gateway upload, live or expired, is visible to its uploader and to holders
  of `uploads.view_all`; a study the tenant owns, or has no upload of, is visible to the tenant. It does not
  ask whether the files are still in Orthanc (results outlive the local copy).
- Predict: when the model declares `upstreamInputs` and `additionalMetadata.upstreamRuns` is present,
  api-pacs resolves every job **on the server** and sets
  `additionalMetadata.upstreamResults = {role: {modelId, modelVersion, jobId, completedAt, result}}`.
  Any client-sent `upstreamResults` is dropped (it is not declared, so `declaredAdditionalMetadata`
  already removes it).
- A job of a procedure phase other than the diagnostic one (study-service `run_phase`, or the phase its
  `phase_plan` names; e.g. `post_pci`) is never an upstream input: the whole request answers 400
  (`INVALID_PAYLOAD` for derive-inputs, `INFERENCE_INPUT_INVALID` for predict) and nothing reaches the model.
- Resolution of one job, refused (logged, and passed to the model as `{role: {"jobId", "error": code}}`
  with no result) unless all hold: same tenant, same
  `StudyInstanceUID`, status completed, valid result JSON, the caller may read that model's results
  (same check as `GET .../jobs/{jobId}/result`), and the job's model maps (viewer model directory:
  model name + version → model-info `modelId`) to one of the role's `modelIds`. Unknown roles are ignored.
  Codes: `not_found` (no such job for this tenant and study, or a study the user may not read),
  `not_completed`, `not_allowed` (model not on the whitelist, or results the user may not read),
  `unavailable` (study-service could not answer). The model shows a fixed text per code, never the code
  itself.

## 4. Model container

- `POST /inference/derive-inputs` `{"upstreamResults": {...}}` → the preview above. CPU only, no model load.
- `/inference/predict` reads `additionalMetadata.upstreamResults`; a blank form field takes the computed
  value; the JSON result stores `predictions.aiInputs = {values, sources, warnings, counts}` and the report
  lists each value with its source run. `counts` are display-only JEPA segment counts (`stenosis_severe`,
  `stenosis_possible` from JEPA's `display_state`, `calcif_segments_{aki,macehf}`); the models read the
  continuous values (probabilities and sums). From angiogram 1.2.3 `stenosis_possible` is shown as "N flagged by the
  model (to verify)", and `aiInputs.wording` is `"flagged"` when it is not 0; a result without it keeps "N possible".
  A 1.2.2 container answers 422 to a result with `aiInputs.wording`: after a rollback to 1.2.2, run those studies again.
- `/inference/render-report` regenerates a stored result and refuses one it would not have written, so a
  stored `aiInputs` cannot inject values into a report.

## Security

- The client sends job ids only; results are always resolved on the server (section 3), so a user cannot
  feed a model results of another study or tenant, or results they may not read.
- The whitelist is per role (`modelIds`); a run of another model is refused even if its JSON looks right.
- A refused or unreadable role adds a warning and leaves its fields missing; the model still scores, and the
  report says so. A JEPA column is also left missing, with a warning, when the run read no video or one of
  its segments is missing, unreadable or not assessed (a run of one coronary side): never 0.

## Later

- "Else run": offer to run a missing upstream model from the picker, then refresh.
- Automatic runs (ingestion) could use the newest runs without a form.
