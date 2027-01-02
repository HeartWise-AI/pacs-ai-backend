# AI usage log (MedLog)

PACS-456. Every model execution is logged as MedLog-style events in the
existing Elasticsearch, with no person or patient identifier in clear.

## Flow

1. **Outbox (Postgres, migration 000019).** A trigger on
   `ingestion_processing_jobs` writes the events in the same transaction as the
   job change:
   - `inference-start` when a job is created or retried;
   - `human-output` when it reaches `completed`, `failed`, `skipped` or
     `cancelled`, with `parent_event_id` set to the run's start.

   Direct `/predict` calls are logged by `medlog.Recorder` (start and output).
   A trigger error never blocks the job write: it is raised as a warning and
   shows up as a count mismatch.
2. **Chain (api-pacs `MedLogWorker`, every 10 s).** Each event is
   pseudonymised and validated. It is then linked into its tenant's SHA-256
   hash chain, where `chain.seq`, `chain.prev_hash` and `chain.hash` cover the
   whole document. The raw `source` column is cleared, and the chain head is
   kept in `medlog_chain`. An event that fails validation is set aside: it
   gets no place in the chain (so it leaves no gap) and its raw `source` is
   replaced by `facts`, the same facts with pseudonyms for identifiers.
3. **Ship.** The worker creates each event in the data stream
   `medlog-events-<tenant>` with `_id = event_id`. A resend of an existing
   event is accepted, not duplicated.
4. **Archive (optional).** When `MEDLOG_ARCHIVE_DIR` is set, each finished UTC
   day is written once as `<dir>/<tenant>/<day>.ndjson`, with a `.sha256`
   manifest that holds the digest and the chain head. Files are created
   read-only and never rewritten. On MHI the directory is on the NAS.

## Pseudonyms

There is one helper, `logredact.Pseudonym(tenant, kind, value)`, which returns
64 hex characters:

```
HMAC-SHA256(TenantKey(tenant), kind + ":" + value)
TenantKey(tenant) = HMAC-SHA256(LOG_REDACTION_KEY, "pacs-ai/pseudonym/v1/" + tenant)
```

Every audit index uses it: logins, retrieved_studies, find_modality_studies,
predict_inference_models, stored_custom_series, admin_members, admin_invites,
signed_consents and study_uploads. It covers names, licence numbers,
patient IDs and DICOM UIDs. User emails stay in clear in the audit indexes
(decision 2026-12-08) so admins can read who did what; the AI usage log names
users only by pseudonym. `predict_inference_models` keeps only the names of
the additional metadata, not their values.

The admin audit search also matches the pseudonym of the text the admin types,
so searching by email or UID still works.

## Schema (`pacs-ai-medlog/1`)

| Field | Notes |
|---|---|
| `event_id` | Required. A UUID. |
| `event_type` | Required. One of `inference-start`, `internal-artifact`, `human-output`, `user-feedback`, `outcome`. |
| `run_id` | Required on every event. |
| `parent_event_id` | Required on `user-feedback` and `outcome`, and must reference an existing event (enforced by a foreign key). |
| `event_time`, `received_time` | Both stored. `@timestamp` equals `event_time`. |
| `actor` | `{type, id}`. `id` is a user pseudonym; `type` is `user` or `system`. |
| `model` | `{name, version}`. |
| `target` | `{type: study/series/instance, id, study_id}`. All IDs are pseudonyms. |
| `status`, `reason` | Coded `{system, code}` values. |
| `output_ref` | Points to the result in study-service. Results and chat text stay in their own stores. |
| `x` | Local additions only, with keys named `x-<name>`. |

Bulk exports of model outputs (the AI Predictions JSON Lines export) are
logged as `internal-artifact` events with trigger `data-export` and status
system `https://pacs-ai.co/medlog/data-export`; see
[predictions-jsonl-export.md](predictions-jsonl-export.md).

The Elasticsearch mapping is `dynamic: strict`, so a document with an unknown
field is rejected.

## Operations

- **Set up Elasticsearch.** `elasticsearch/setup-security.sh` creates:
  - the ILM policy `medlog-events`;
  - the index template `medlog-events`;
  - the `api_pacs_audit` role's rights on `medlog-events-*`.

  Retention is `MEDLOG_RETENTION_DAYS`: the default is 183 and the minimum is
  183 (six months). Choosing the final retention is still open.
- **Verify a chain.** Run `docker exec api-pacs api-pacs medlog-verify <tenant>`.
  It prints a JSON report and exits 0 when the chain is OK. It fails when an
  event has waited over a minute to be chained (`pending_over_a_minute`) or to
  reach Elasticsearch (`missing_from_elasticsearch`), so also while the worker
  or Elasticsearch is down.
- **Handle set-aside events.** `medlog_outbox.status` is `pending`, `chained`,
  `shipped`, `set_aside` or `acknowledged` (moves: `internal/medlog/status.go`,
  enforced by migration 000029). `medlog-verify` fails while a tenant has
  `set_aside` events. In the api-pacs container:
  - `api-pacs medlog-set-aside <tenant>` lists them, with the reason;
  - `api-pacs medlog-requeue <tenant> <event-id>` sends one back once its cause
    is fixed (parent first); it takes the next place in the chain;
  - `api-pacs medlog-acknowledge <tenant> <event-id> "<reason>"` closes it for
    good. The report still counts it under `acknowledged`.

  An api-pacs older than migration 000029 cannot set an event aside after it:
  its chain step fails and is retried, and the events wait until the new version
  starts.
- **Check counts.** Every job should have one `inference-start` per execution
  and one `human-output` per terminal state:

  ```sql
  SELECT event_type, COUNT(*) FROM medlog_outbox GROUP BY 1;
  SELECT COUNT(*) FROM medlog_outbox WHERE rejected_at IS NOT NULL OR (hash IS NOT NULL AND shipped_at IS NULL);
  ```
- **Disable the worker.** Set `MEDLOG_WORKER=false`. Events keep accumulating
  in the outbox.
- **Run the tests.**
  - Unit: `go test ./internal/medlog ./internal/logredact`.
  - Integration: `SCHEMA=<pg_dump --schema-only> api-pacs/internal/medlog/integration.sh`.

## One log for every AI event (PACS-455, P1)

| What | How it reaches the log | run_id | Trigger code |
|---|---|---|---|
| Automatic screening | trigger on ingestion_processing_jobs | api-pacs job id | auto-screening |
| Viewer run (click, upload auto-run, wake) | same; the origin is in ingestion_processing_run_origins | job id | viewer-request, upload-autorun, wake-run |
| Reprocess (one study, batch) | same | job id | reprocess, reprocess-batch, chat-archive |
| Legacy import | same | job id | legacy-import |
| Direct /predict | medlog.Recorder | predict-<uuid> | direct-predict |
| Model vote set, changed, withdrawn | Recorder.RecordFeedback after the Firestore write (dedupe key) | the rated job id | (user-feedback) |
| Write to Study (result accepted) | Recorder.RecordAcceptance after a successful store-back (dedupe key) | the written job id, else model:<model> | (user-feedback) |
| Chat turn, tool calls, chat vote | cardio-agent outbox, then POST /v1/internal/medlog/events | chat-<message id> | chat-turn |
| study-service jobs not started by api-pacs (chat, remote, rerun, companion) | study-service outbox, then the same endpoint | ss:<job id> | chat-agent, remote-api, ss-rerun, companion |

Every event in schema `pacs-ai-medlog/2` carries a coded `trigger`, `model.kind`
(vision, llm, measurement, tool) and, for user-feedback, a `feedback` object:
`rating` (up, down, none), `reasons` (codes only), `action` (set, changed,
withdrawn), `rater_role`, `has_comment` (the comment itself is never logged).
Version 1 documents stay valid.

**Producer.** Every event chained from now on names its `producer`: `api-pacs`
for the events api-pacs writes itself, otherwise the intake producer
(`cardio-agent`, `study-service`). Events chained before have no producer and
are never rewritten; `medlog-verify` hashes the stored documents, not a
rebuild, so they still verify.

**Reprocess.** The per-study button logs `reprocess`. The batch endpoint
(`/worklist/studies/reprocess-batch`) always logs `reprocess-batch`, even when
only one study is selected.

**Write to Study.** When a user writes a model report to the study
(`/v1/orthanc/modality/{id}/study/{uid}/series/store`), api-pacs logs a
user-feedback event with `feedback.action` `accepted` and `feedback.rating`
`none` (an acceptance, not a vote). The actor is the user's pseudonym. The
parent is the human-output of the written execution (the `executionID` form
field the viewer already sends, `<processing run>:<execution>`). An execution
with no logged output (a result older than the log) is logged on the model as
a whole (`run_id model:<model>`, `feedback.scope` `model`). The dedupe key is a
pseudonym of execution and destination modality, so the same write is logged
once. A failed store logs nothing.

**Origins the viewer claims.** A viewer run may send `origin`:
- `upload-autorun` is kept only when the study is a live upload of the tenant
  (`tenant_study_uploads`). Otherwise api-pacs stores
  `client-upload-autorun`, logged as trigger `viewer-request` with
  `x-client_origin: upload-autorun` and `x-origin_source: client`.
- `wake-run` has no server-side record, so it is kept but logged with
  `x-origin_source: client`.

**Intake.** `POST /v1/internal/medlog/events`, `Authorization: Bearer <token>`, with
`MEDLOG_SERVICE_TOKENS=cardio-agent:<token>,study-service:<token>` (24+ chars).
A producer may hold several tokens (one per host), so each can be revoked alone.
A CardioAgent on another host with its own database (wise-training) sends its
chat events itself (cardio-agent #985) to `https://<host>:8443/medlog/events`:
POST only, from `NGINX_STUDY_SERVICE_ALLOWED_IP` only, with its own `cardio-agent` token.
- Docker network only: nginx denies `/api/v1/internal/medlog/`.
- Body `{"events":[...]}`, at most 200 events and 512 KiB. A batch is stored all or nothing.
- Identifiers are sent raw and pseudonymised by api-pacs.
- Each producer may only create its own runs: `chat-` for cardio-agent; `ss:`, `eph-`, `pre-` for study-service.
- A feedback or outcome event may point to any run through its parent.
- A study-service event for a job api-pacs already logs is `skipped`.

| Status | Meaning |
|---|---|
| 201 | Created |
| 200 | Replayed (same event_id, same content) |
| 400 | Invalid event (unknown fields and free text are rejected) |
| 401 | Missing or wrong token |
| 403 | The producer may not create that run |
| 409 `event_id_conflict` | Same event_id, different content |
| 409 `parent_pending` | Parent not logged yet; retry later |

**Back-fill of stored model votes.** Run `api-pacs medlog-backfill-feedback <tenant>`.
It prints counts only and adds nothing if run again.

**One trigger field for every event.** The Elasticsearch runtime field `run_trigger_code` gives each event its trigger code:
- `trigger.code` when the event has one;
- otherwise the version 1 `x-run_trigger` mapped to the same codes (`AUTO` → `auto-screening` and so on);
- `feedback` for user-feedback;
- `direct-predict`;
- before all of these, the code of the event's run in `elasticsearch/medlog-trigger-overrides.txt` (`run_id|code`), when an older run's origin was established later;
- `by-study` for study-service runs recorded before origins existed (CardioAgent chat or the remote token).

**Correcting the origin of older runs.** When the origin of a run logged as `by-study` is established later,
append an annotation event per model-run event (parent = that event, dedupe key `annotate-trigger-fix:<event_id>`,
`x-supersedes` = the earlier annotation) and add the run to `elasticsearch/medlog-trigger-overrides.txt`,
then re-run the Elasticsearch setup. Codes used so far: `script-backfill` and `script-benchmark` (one-off
scripts run inside study-service) and `remote-api`.

Use it in Kibana and in queries; stored documents are never rewritten, because they are hash-chained.
