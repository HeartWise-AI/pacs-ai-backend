# Upstream model inputs (a model that reads other models' stored results)

Status: draft, 2026-12-14. First user: VENTRIC-AI angiogram 1.1.0.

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

## 2. Viewer (pre-inference form)

When the selected model has `upstreamInputs`:

1. From `GET /v1/inference/worklist/studies/{uid}/latest-results`, list per role the **completed** runs of
   this study whose `artifactModelId` is in the role's `modelIds` (the `runs` history of each entry). Show
   them only for the declared `modality` (XA).
2. Show an "AI inputs from this study" block above the AI fields: one picker per role (label, version,
   completion time), **default = newest completed run**. No run: "Not available" (the field stays blank
   and is scored as missing; a later version may offer "Run it").
3. On open and on every picker change, call **derive-inputs** (section 3) with the chosen job ids and
   pre-fill the role's fields with `fields[id].value`, marked "from <label> <version>". A field whose
   `sameForAllModels` is false shows `columns` (AKI / MACE-HF values) as a hint.
4. The user may type over a pre-filled value; a typed value wins. Keep track: send a field only when the
   user typed it. Pre-filled values are **not** sent as form values (the model recomputes them from the
   results, per outcome model).
5. On Run, add `"upstreamRuns": {"<role>": "<studyServiceJobId>", ...}` to `additionalMetadata` (only roles
   with a chosen run).

## 3. api-pacs

- `POST /v1/inference/worklist/studies/{studyInstanceUID}/models/{modelId}/derive-inputs`
  body `{"upstreamRuns": {"cathef": "<jobId>", ...}}` →
  `{"fields": {"ai_lvef_pct": {"value": 54.2, "columns": {...}, "source": "cathef", "sameForAllModels": true}, ...},
    "sources": {...}, "warnings": [...]}` (the container's `/inference/derive-inputs` answer).
- Predict: when the model declares `upstreamInputs` and `additionalMetadata.upstreamRuns` is present,
  api-pacs resolves every job **on the server** and sets
  `additionalMetadata.upstreamResults = {role: {modelId, modelVersion, jobId, completedAt, result}}`.
  Any client-sent `upstreamResults` is dropped (it is not declared, so `declaredAdditionalMetadata`
  already removes it).
- Resolution of one job, refused (role skipped, warning logged) unless all hold: same tenant, same
  `StudyInstanceUID`, status completed, valid result JSON, the caller may read that model's results
  (same check as `GET .../jobs/{jobId}/result`), and the job's model maps (viewer model directory:
  model name + version → model-info `modelId`) to one of the role's `modelIds`. Unknown roles are ignored.

## 4. Model container

- `POST /inference/derive-inputs` `{"upstreamResults": {...}}` → the preview above. CPU only, no model load.
- `/inference/predict` reads `additionalMetadata.upstreamResults`; a blank form field takes the computed
  value; the JSON result stores `predictions.aiInputs = {values, sources, warnings}` and the report lists
  each value with its source run.

## Later

- "Else run": offer to run a missing upstream model from the picker, then refresh.
- Automatic runs (ingestion) could use the newest runs without a form.
