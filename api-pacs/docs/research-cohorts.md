# Research cohorts

A research cohort is a saved, tenant-scoped definition of a set of exams whose
AI outputs a research team exports again and again, without PHI. Its export is
the [AI Predictions JSON Lines export](predictions-jsonl-export.md) narrowed to
the cohort: same lines, pseudonyms, result filtering, bounds and MedLog events.

Typical use: an external collaborator (e.g. a McGill group) agrees on a cohort
with the site, a site administrator creates it once, freezes it when the
membership is final, and the researchers download the export with the CLI
below whenever they need it.

## Data model (migration 000024)

`research_cohorts`

| Column | Notes |
|---|---|
| `id` | UUID |
| `tenant_id` | the session's tenant; every query is scoped to it |
| `name`, `description` | free text written by the creator (max 120 / 1000 characters). Do not put patient identifiers in them |
| `kind` | `filters` or `studies` |
| `filters` | kind `filters`: `view` (`all` default, or `automatic`), `model`, `status`, `modality`, `from`, `to`: the export's filters. The free-text search `q` and `launchedBy` are not accepted (they can hold identifiers); `view=mine` is refused (a cohort is shared) |
| `study_instance_uids` | kind `studies`: 1 to 1000 Study Instance UIDs given by an authorised user. Stored on the server only: the API returns their count, never the UIDs, and exports carry `s_` pseudonyms |
| `created_by`, `created_at` | user ID and time |

`research_cohort_snapshots` (frozen memberships)

| Column | Notes |
|---|---|
| `cohort_id`, `version` | versions start at 1 and are never reused; deleted with the cohort |
| `study_instance_uids`, `study_count`, `truncated` | the exams the cohort selected when frozen, most recent activity first, at most 1000 (`truncated` when more matched) |
| `frozen_by`, `frozen_at` | |

**Freeze** resolves the live definition now (filters: the export's selection;
studies: the listed exams that have AI runs in the tenant) and stores it as the
next version. An export of version N lists exactly those exams and only the
runs created up to `frozen_at`, so it is reproducible: the same lines, except
that a run still in progress when the cohort was frozen may show a later
status. Only the `model` filter still applies to a frozen version (it selects
lines, not exams).

## Endpoints

All under `/v1/inference`, behind authentication, policy acceptance and the
`research.cohorts` permission. The tenant and user always come from the
session; a cohort of another tenant answers 404.

| Method and path | Notes |
|---|---|
| `GET /research/cohorts` | the tenant's cohorts, newest first (counts only) |
| `POST /research/cohorts` | `{"name","description", and "filters" or "studyInstanceUIDs"}` → 201 with the cohort. Body at most 256 KiB, unknown fields refused |
| `GET /research/cohorts/{cohortId}` | the cohort and its frozen versions (`version`, `studyCount`, `truncated`, `frozenBy`, `frozenAt`) |
| `DELETE /research/cohorts/{cohortId}` | deletes the cohort and its versions. Only its creator or an OWNER/ADMIN (403 otherwise) |
| `POST /research/cohorts/{cohortId}/freeze` | → 201 with the new version. 409 if two freezes race |

Create, freeze and delete answer 503 `COHORT_AUDIT_UNAVAILABLE`, changing
nothing, when their MedLog event cannot be written.
| `GET /research/cohorts/{cohortId}/export.jsonl` | `version`: empty = latest frozen version, else the live definition; `live`; or `N`. `results=false` leaves the stored results out |

The export's last line is the predictions export's summary plus
`cohort_id`, `cohort_version` (0 = live definition) and `cohort_frozen_at`
(frozen versions only). A file without the summary line was cut short.
Bounds (1000 exams, 20000 lines), `X-Export-Truncated`, 503
`EXPORT_PSEUDONYM_KEY_MISSING` / `EXPORT_AUDIT_UNAVAILABLE` and model access
(research-only models withheld from a USER's role) are those of the
predictions export.

Example:

```
curl -fsS -H "Authorization: Bearer $PACS_AI_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"JEPA XA 2026","filters":{"view":"automatic","model":"DeepCORO-JEPA","modality":"XA","from":"2026-01-01T00:00:00Z"}}' \
  "$PACS_AI_BASE_URL/v1/inference/research/cohorts"
```

## Permission: `research.cohorts`

A new grantable permission in the custom-roles catalog
(`module/access/domain/entity/Access.go`). OWNER and ADMIN hold it by default,
like every permission; a USER gets it only through a custom role that lists
it (Settings → Roles). It is separate from `results.view_all` on purpose:

- a cohort export reads the AI outputs of **any** exam of the workspace (a
  filters cohort exports like `view=all`), so a holder can export
  tenant-wide pseudonymised outputs without seeing the AI Predictions "all"
  view in the viewer;
- `results.view_all` does not give cohort access, so existing custom roles
  are unchanged.

Grant it only to accounts used for research exports (e.g. a dedicated
service account whose token the collaborator uses).

## MedLog

- Cohort created, frozen, deleted: one `internal-artifact` event each, run
  `cohort-<cohort id>`, trigger `research-cohort`, status
  `created`/`frozen`/`deleted` (system `https://pacs-ai.co/medlog/research-cohort`),
  with `x-cohort_id`, `x-cohort_kind`, `x-study_count`, `x-cohort_version` and
  `x-truncated` (freeze) and the filters as `x-filter_<name>`. No study UID,
  MRN or accession; the user is a pseudonym. **Fail closed:** the event is
  written to `medlog_outbox` (same database) in the same transaction as the
  change, so if it cannot be written the change is rolled back and the
  request answers 503 `COHORT_AUDIT_UNAVAILABLE` (also when MedLog is not
  configured).
- Every cohort export: the predictions export's `data-export` start and end
  events, plus `x-cohort_id`, `x-cohort_kind` and `x-cohort_version`. If the
  start cannot be logged the export answers 503 and writes nothing.

## Migration (apply by hand)

api-pacs does not run migrations. Before deploying this version, apply
`infrastructures/database/postgresql/migrations/000024_research_cohorts.up.sql`
to the api-pacs PostgreSQL database (MHI: by hand, as for 000013–000023):

```
docker exec -i <postgres container> psql -v ON_ERROR_STOP=1 -U <user> -d <database> \
  < api-pacs/infrastructures/database/postgresql/migrations/000024_research_cohorts.up.sql
```

It only creates two tables and their indexes (idempotent). Without it the
cohort endpoints answer 500 `DATABASE_ERROR`; nothing else is affected.
Rollback: `000024_research_cohorts.down.sql` drops both tables (and every
cohort).

## Researcher CLI

`api-pacs/scripts/pacs_ai_cohorts.py` (Python 3, standard library only):

```
export PACS_AI_BASE_URL=https://<site>/api   # the root that serves /v1/...
export PACS_AI_TOKEN=<bearer token of an account holding research.cohorts>
python3 pacs_ai_cohorts.py list
python3 pacs_ai_cohorts.py show <cohort-id>
python3 pacs_ai_cohorts.py export <cohort-id> --out jepa-xa-v2.jsonl --version 2
python3 pacs_ai_cohorts.py export <cohort-id> --out live.jsonl --version live --no-results
```

The token is read from the environment only. The base URL must be https
(`PACS_AI_ALLOW_HTTP=1` for local testing). `export` writes `<out>.part` and
renames it only when the summary line arrived; it exits 1 on an error or a cut
download (the partial file is kept) and 3 when the export hit the bounds
(`truncated`). There is no resume: download again.
