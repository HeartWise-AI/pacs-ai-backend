# AI Predictions JSON Lines export (research)

`GET /v1/inference/predictions/export.jsonl` exports model outputs for a cohort
without PHI, for research analysis. It is the CSV export
(`/v1/inference/predictions/export.csv`) with pseudonymous identifiers and the
stored model results. Both carry the stored outcome of the run (`run_outcome`,
and "Run outcome" as the last CSV column).

## Access and scope

- An authenticated session that accepted the policies **and holds
  `results.view_all`** (ADMIN and OWNER by default; custom roles can be given
  it). Other users get 403. The CSV export stays open to every user. The
  tenant, user and role come from the session, never from the query.
- Same selection: `view` (`mine`, `automatic`, `all`; `all` needs
  ADMIN/OWNER or `results.view_all`), `q`, `model`, `status`, `modality`, `from`, `to`,
  `launchedBy`. Models withheld from the session's access are left out.
- `results=false` leaves the stored results out (no study-service lookups).
  Default `true`.
- At most 1000 exams (most recent first) and 20000 lines. `X-Export-Truncated`
  is `true` when more exams matched; the summary line says whether the export
  was cut.

## Configuration

| Variable | Notes |
|---|---|
| `PACS_AI_EXPORT_PSEUDONYM_KEY` | Pseudonym secret, at least 32 characters (`openssl rand -hex 32`). Unset or shorter: the export answers 503 `EXPORT_PSEUDONYM_KEY_MISSING` and writes nothing. Keep it stable: a new key gives new pseudonyms. |
| `STUDY_SERVICE_BASE_URL`, `STUDY_SERVICE_OPERATOR_TOKEN` | Already set for the viewer; used to read results and run labels. |

## Pseudonyms

```
<prefix> + first 32 hex of HMAC-SHA256(PACS_AI_EXPORT_PSEUDONYM_KEY,
                                       "pacs-ai/export/v1" NUL tenant NUL kind NUL value)
```

Prefixes: `p_` patient (MRN), `s_` study (Study Instance UID), `a_` accession
number, `r_` run, `e_` execution. The same value of the same tenant always gets
the same pseudonym, so rows of different exports link; another tenant gets
another pseudonym. The key is separate from `LOG_REDACTION_KEY`, so export
pseudonyms cannot be joined with the audit logs.

## Lines

One JSON object per model execution (`"record": "prediction"`):

| Field | Notes |
|---|---|
| `patient_pseudonym` | `p_…`, null when no patient ID is stored |
| `study_pseudonym` | `s_…` |
| `accession_pseudonym` | `a_…`, null when no accession number is stored |
| `run_pseudonym`, `execution_pseudonym` | `r_…`, `e_…` |
| `modality` | dispatch modality, else the exam's modalities |
| `exam_date` | study date only, `YYYY-MM-DD` |
| `model_name`, `model_version` | |
| `model_id` | model-info modelId resolved from the tenant's model directory (name + version, as the upstream inputs do); null when unknown |
| `run_labels` | canonical label codes the platform set on the run from the model's facts (source `automatic`, e.g. `DIAGNOSTIC`); labels typed by users are free text and are never exported; null when the labels could not be read |
| `run_phase` | procedure phase the execution was dispatched for; always `diagnostic`, the export holds no other |
| `effective_run_phase` | phase its result counts as: a person's label (e.g. `POST-PCI`) wins over `run_phase`; null when study-service did not say it |
| `status` | `completed`, `failed`, `skipped`, `cancelled`, `expired`, `stalled`, `running`, `queued`, `waiting` |
| `run_outcome` | stored outcome of the run: `SUCCESS`, `SUCCESS_WITH_SKIPS`, `PARTIAL_SUCCESS`, `NO_RESULT`, `FAILED`, `CANCELLED`; null while the run is active |
| `trigger` | `auto` or `manual`; `trigger_detail` is the stored trigger (`AUTO`, `LEGACY_IMPORT`, `VIEWER_REQUEST`, `MANUAL_REPROCESS`) |
| `run_number` | |
| `skip_reason_code` | code only; free-text messages are not exported |
| `created_at`, `started_at`, `completed_at`, `duration_seconds` | UTC |
| `result` | `predictions` and `diagnosis` of the stored study-service result; every other key is dropped. Every DICOM UID inside (a UID-shaped string, any string under a key ending in `uid`, or a UID used as an object key, e.g. JEPA explainability series/instance UIDs) is replaced by its `u_` pseudonym |
| `result_status` | `included`, `not_requested`, `not_completed`, `unavailable` (lookup failed or job did not match), `unrecognized` (no predictions/diagnosis), `other_phase` (a person labelled the run as one of another phase: see `effective_run_phase`; its predictions are left out) |

The last line is `{"record":"summary","format":"pacs-ai-predictions-jsonl/1",
"rows",…,"exams",…,"truncated",…,"max_exams",…,"max_rows",…,"generated_at",…}`.
A file without it was cut short.

No MRN, patient name, birth date, Study Instance UID, accession number, user
ID or free-text label is written.

The viewer has no button for this export yet (planned separately).

To export the same selection again and again (a saved filter set, an explicit
list of studies, or a frozen membership for reproducible re-exports), use a
[research cohort](research-cohorts.md).

## MedLog

Every export is logged in the AI usage log before the first line is written
(`internal-artifact`, run `export-<uuid>`, trigger `data-export`, status
`started`), and again when it ends (`completed` or `failed`, child of the start)
with `x-format`, `x-row_count`, `x-exam_count`, `x-truncated`,
`x-include_results` and the filters as `x-filter_<name>`. The user is a
pseudonym; the free-text search is only logged as `x-search_used` and a
`launchedBy=user:<id>` filter as `user`. If the start cannot be logged the
export answers 503 `EXPORT_AUDIT_UNAVAILABLE` and writes nothing.
