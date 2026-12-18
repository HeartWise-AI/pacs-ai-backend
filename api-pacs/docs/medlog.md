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
   kept in `medlog_chain`. An event that fails validation is set aside in
   `rejected_at` / `last_error`.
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

## Schema (`pacs-ai-medlog/1` and `/2`)

| Field | Notes |
|---|---|
| `event_id` | Required. A UUID. |
| `event_type` | Required. One of `inference-start`, `internal-artifact`, `human-output`, `user-feedback`, `outcome`, `annotation`. Deployment facts use `deployment` (schema `/3`, below). |
| `run_id` | Required on every event. Deployment facts use a bounded `deploy:` prefix (never an inference job id). |
| `parent_event_id` | Required on `user-feedback` and `outcome`, and must reference an existing event (enforced by a foreign key). Forbidden on `deployment`. |
| `event_time`, `received_time` | Both stored. `@timestamp` equals `event_time`. |
| `actor` | `{type, id}`. `id` is a user pseudonym; `type` is `user` or `system`. |
| `model` | `{name, version}`. |
| `target` | `{type: study/series/instance, id, study_id}`. All IDs are pseudonyms. Forbidden on `deployment`. |
| `status`, `reason` | Coded `{system, code}` values. |
| `output_ref` | Points to the result in study-service. Results and chat text stay in their own stores. |
| `deployment` | Typed deployment object (`pacs-ai-medlog/3` only). See below. |
| `x` | Local additions only, with keys named `x-<name>`. |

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
  It prints a JSON report and exits 0 when the chain is OK.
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
| Reprocess (one study, batch) | same | job id | reprocess, reprocess-batch |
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

## Deployment events (A7.1 / `pacs-ai-medlog/3`)

MedLog is the future authoritative audit history for model-deployment facts
(follow-up to A5 / `docs/deployment-audit.md`). **A7.1 defines and tests the
contract only.** No production writer switch happens here: A5 continues to
write `deployment_audit_outbox`, and A7.2 will persist through MedLog using
`medlog.BuildDeployment`.

### Field mapping (A5 → MedLog)

| A5 field | MedLog field |
|---|---|
| `eventId` | `event_id` |
| `occurredAt` | `event_time` / `@timestamp` (UTC) |
| `siteId` | `deployment.site_id` |
| `tenantId` | `tenant_id` |
| `registrationId` | `deployment.registration_id` |
| `operationId` / `operationSeq` | `deployment.operation_id` / `operation_seq` |
| `activationId` / seq (A7.3) | `deployment.activation_id` / `activation_seq` on successful switches; clinical runs carry `x-activation_*` |
| `kind` | `deployment.action` via `MapA5Kind` |
| `stage` / `outcome` / `reasonCode` | `deployment.stage` / `outcome` / `reason_code` (allowlisted codes only) |
| `attribution.*` | `deployment.attribution.*` as tenant-scoped pseudonyms |
| `source` / `target` digests | `deployment.source` / `target` (no patient / DICOM UIDs) |
| A5 chain | unchanged; A5 verifier stays separate. Legacy import fields live under `deployment.legacy` for A7.4 |

`run_id` is required by the outbox. Deployment facts use a **bounded,
event-specific** value that is never an inference job id:

- operation-scoped: `deploy:op:<operation_id>`
- pre-operation denial / host observation: `operation_id` is namespaced as
  `denied:<correlation_id>` or `host:<correlation_id>` (matching A5
  `recorder.go`), and `run_id` is `deploy:corr:<that operation_id>` — never
  copy a bare correlation id into `operation_id` as `deploy:op:…`

No fabricated patient, clinical `target`, `parent_event_id`, model run or
result is invented to pass validation. Pre-operation denials carry a stable
`correlation_id`, `operation_seq = 1`, and **no** activation id/seq.
`site_id` is required on the draft (fail closed); there is no `PACS_SITE_ID`
or `"unknown"` fallback. Principals whose `TenantID`/`SiteID` disagree with
the draft are rejected.

Fact kinds: `committed`, `rejected`, `uncertain`.

Until A7.2 enables a MedLog deployment writer, the outbox worker's clinical
`Build` path refuses `event_type=deployment` (`deployment events must use
BuildDeployment`), so any stray deployment row is set aside
(`rejected_at` / `last_error`) and left out of the chain.

### Producer existence table

| Action | Producer today |
|---|---|
| `transition` | `deploymentaudit.Recorder.RecordTransition` |
| `denied` | `deploymentaudit.Recorder.RecordDenied` |
| `cancelled` | RecordTransition on interrupted ops |
| `cleanup_warning` | RecordTransition when cleanup warning retained |
| `host_observe` | `deploymentaudit.Recorder.RecordUnknownHostChange` |
| `execute`, `rollback`, `plan_create`, `plan_approve`, `drift`, `reconcile`, `retire`, `emergency` | **reserved** (no deterministic A5→MedLog producer yet; do not emit) |

### Sanitized JSON example

```json
{
  "@timestamp": "2026-12-17T20:00:00.000000Z",
  "schema_version": "pacs-ai-medlog/3",
  "event_id": "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
  "event_type": "deployment",
  "run_id": "deploy:op:operation-1",
  "event_time": "2026-12-17T20:00:00.000000Z",
  "received_time": "2026-12-17T20:00:01.000000Z",
  "tenant_id": "tenant-a",
  "producer": "api-pacs",
  "actor": {"type": {"system": "https://pacs-ai.co/medlog/actor-type", "code": "user"}, "id": "<64-hex-pseudonym>"},
  "model": {"name": "DeepCORO-SCAD", "version": "1.2.0", "kind": "vision"},
  "status": {"system": "https://pacs-ai.co/medlog/deployment-outcome", "code": "PENDING"},
  "deployment": {
    "site_id": "site-a",
    "operation_id": "operation-1",
    "operation_seq": 1,
    "registration_id": "registration-1",
    "action": "transition",
    "stage": "resolve_active",
    "outcome": "PENDING",
    "fact_kind": "committed",
    "attribution": {
      "requesting_human": "<64-hex-pseudonym>",
      "effective_actor": "<64-hex-pseudonym>",
      "origin": "authenticated",
      "origin_authenticated": true
    },
    "source": {"image_digest": "sha256:…", "container_id": "c-old"},
    "target": {"image_digest": "sha256:…", "catalog_version_id": "cat-2"}
  },
  "chain": {"seq": 0, "prev_hash": "", "hash": ""}
}
```

Approver is omitted unless an authenticated approval subject was supplied.
Unknown origin is recorded as `origin: "unknown"` with
`origin_authenticated: false` — never invented.

### Privacy and intake isolation

- Attribution is derived only from `identity.Principal` (plus an optional
  verified approver subject). Request-supplied actor strings are ignored.
- Allowlisted codes only. Secrets, PHI, DICOM UIDs, free-text errors and
  arbitrary payloads are rejected before durable write.
- Remote intake (`POST /v1/internal/medlog/events`) **cannot** mint
  `event_type=deployment`, cannot use a `deploy:` `run_id`, and cannot attach
  a `deployment` object or `x-deployment*` / `x-operation_id` /
  `x-operation_seq` / `x-correlation_id` / `x-registration_id` /
  `x-activation_*` fields to a clinical event — even with a valid clinical
  service token. Clinical producers (`cardio-agent`, `study-service`) keep
  working unchanged. Deployment documents reject any `x-*` fields.

### Schema compatibility and clinical counts

- Clinical writers keep emitting `pacs-ai-medlog/2`. Deployment builders emit
  `pacs-ai-medlog/3` if and only if `event_type=deployment` (v2 deployment
  docs and v3 clinical docs are rejected). Verify/Parse accept `/1`, `/2`
  and `/3`.
- `omitempty` on zero-valued deployment fields (and pointer `source`/`target`)
  avoids hash churn from newly serialized zeros or empty `{}`.
- Pre-change v1/v2 sealed fixtures must verify byte-for-byte; A5's separate
  verifier is unchanged.
- Clinical usage totals and job-coverage exclude deployment rows. The
  job-coverage `since` CTE is
  `WHERE tenant_id = $1 AND event_type <> 'deployment'`
  (`ClinicalOutboxSincePredicate` / `jobCoverageQuery` in `verify.go`) so a
  deployment row cannot widen the coverage window. Admin AI usage
  `SearchQuery` (search + CSV export) also `must_not` `event_type=deployment`.
  Hash-chain archive retains every sealed event (including deployment) for
  integrity; it is not a clinical usage total. Go helpers
  `IsClinicalEventType` / `ClinicalEventTypes` match the clinical filter.

### Per-operation ordering

Within `(site_id, tenant_id, operation_id)`, successors must be contiguous:
`ValidateOperationOrder(lastSeq, nextSeq)` requires `nextSeq == lastSeq+1`
(`lastSeq` is 0 when no prior fact exists). A7.2 must call this before durable
write. Migration `000025` adds a lookup index on
`(site_id, tenant_id, operation_id, operation_seq)`; the Go helper is the
contract guard (the unique dedupe index alone does not prove succession).

### Migration `000025`

Additive columns on `medlog_outbox`: `site_id`, `operation_id`,
`operation_seq`, `fact_kind`, `deployment_payload_digest`. Constraints require
those fields (and `run_id LIKE 'deploy:%'`, no parent) when
`event_type = 'deployment'`, and forbid them on clinical rows. Unique dedupe
index: `(site_id, tenant_id, operation_id, operation_seq, fact_kind)`.
Tenant/operation lookup index:
`medlog_outbox_deployment_tenant_operation_idx` on `(tenant_id, operation_id)`.
Identical replay vs conflict is decided by `deployment_payload_digest`
equality on that key (helpers: `DeploymentDedupeKey`,
`DeploymentPayloadDigest`, `CompareDeploymentPayloads`).
`DeploymentDedupeKey` must fit `dedupe_key varchar(200)`.

CHECK constraints are added `NOT VALID` then `VALIDATE CONSTRAINT` so the
initial `ALTER` avoids a full table rewrite; `VALIDATE` takes a
`SHARE UPDATE EXCLUSIVE` lock. Operators on a busy site should schedule
`VALIDATE` during a quiet window if concurrent writers are saturated.
If migrations run in a single transaction, `NOT VALID` provides limited
lock relief because `VALIDATE` still runs before commit.
Integration coverage for these constraints lives in
`internal/medlog/integration.sh` (`//go:build integration`); unit CI skips
live Postgres with `SKIPPED_DB_COVERAGE` when `MEDLOG_IT_PG_DSN` is unset.

### Old-reader rollout order (before A7.2 activates writers)

1. Merge A7.1 (this contract, migration, ES template mapping for `deployment`).
2. Apply migration `000025` on each site database.
3. Re-run `elasticsearch/setup-security.sh` (or equivalent) so existing
   `medlog-events-*` streams gain the additive `deployment` mapping.
4. Deploy api-pacs builds that understand schema `/3` (readers/verify/search).
5. Only then merge/activate A7.2 writers.

Readers that still use strict decoders without a `deployment` field must be
upgraded in step 4 before any deployment document is shipped. Until step 5,
deployment outbox rows (if any) remain set aside by the clinical `Build`
path as above.

### Data-preserving downgrade

`000025_medlog_deployment_events.down.sql` is data-preserving. It:

1. Drops `medlog_outbox_deployment_tenant_operation_idx`,
   `medlog_outbox_deployment_operation_idx`, and
   `medlog_outbox_deployment_dedupe_idx`.
2. Drops CHECK constraints `medlog_outbox_clinical_no_deployment_cols`,
   `medlog_outbox_deployment_fields`, `medlog_outbox_deployment_no_parent`,
   and `medlog_outbox_deployment_run_id`.
3. Does **not** delete outbox rows, does **not** rewrite sealed documents or
   chain hashes, and does **not** drop the nullable columns
   (`site_id`, `operation_id`, `operation_seq`, `fact_kind`,
   `deployment_payload_digest`).
4. Leaves `deployment` in the `event_type` allowlist so leftover deployment
   rows do not violate the type check.

Operator procedure:

1. Stop A7.2+ writers (A5 remains authoritative).
2. Archive or drain any `event_type = deployment` outbox rows if present.
3. Apply the `000025` down migration (indexes/constraints only, as above).
4. Column `DROP` is a separate, explicit operator step after archive.

### Interface A7.2 consumes

```go
doc, err := medlog.BuildDeployment(draft, principal, receivedTime)
// then seal + persist with:
//   err = medlog.ValidateOperationOrder(lastSeq, doc.Deployment.OperationSeq)
//   dedupe_key = medlog.DeploymentDedupeKey(...)
//   deployment_payload_digest = medlog.DeploymentPayloadDigest(doc.Deployment)
```

`BuildDeployment` is synchronous and validating. A7.2's `medlog.DeploymentWriter`
persists a durable intent (migration `000026`), appends the validated document
to `medlog_outbox`, and reconciles interrupted writes. The MedLog worker seals
deployment rows into the **existing** per-tenant chain (no second audit chain).
Legacy A5 import uses `LegacyImport` + `ImportedAttribution` (origin
`imported`) so historical actors are pseudonymized rather than attributed to
the operator running the import.

### A7.2 writer selection and recovery

- Env: `DEPLOYMENT_AUDIT_WRITER=a5|medlog` (default **`a5`**). Unknown values
  fail closed. No silent fallback between writers.
- Progress/SSE stay read-only. Remote intake still cannot mint `deployment`.
- Local Postgres durability is required for new mutations when the MedLog
  writer is selected; Elasticsearch outage does not block deployments.
- Crash recovery is site-scoped and paginated (migrations `000027`/`000028`).
  Quarantines are operator-only. Commit proof uses one canonical Firestore
  `transition_receipts/{sequence}` digest prepared before mutation. Active
  writers hold leases with monotonically increasing `fencing_token` on recovery
  takeover so stale writers cannot mutate after claim. Aborted attempts use
  `attempt_id` (intent + outbox attempt-scoped dedupe) so multiple rejections
  at one sequence preserve evidence. Bounded retries with backoff exhaust into
  operator-visible `RETRIES_EXHAUSTED` without starving other operations. A
  cancellable background recovery loop (started with the MedLog writer, stopped
  on process shutdown) consumes expired leases and due `next_retry_at` rows
  without another restart; each pass is timeout-bounded. Deferred interrupt
  recovery reloads live Firestore state before side effects and keeps tracking
  until interrupt persistence succeeds. Correlation denials/host observations
  recover their original fact meaning.
- Startup fatals only on typed systemic failures (`ErrSystemicRecovery` /
  `ErrSystemicDeploymentRecovery` / local durability) — never by string-matching
  `FIRESTORE_ERROR`. Isolated per-operation recovery gaps keep those operations
  blocked without stopping healthy ones.
- Migration `000028` downgrade is data-preserving: it drops only additive
  indexes and retains fencing/attempt columns and evidence. Application
  rollback is `DEPLOYMENT_AUDIT_WRITER=a5` with schema/evidence intact.
- Transition receipts are written even when `DEPLOYMENT_AUDIT_WRITER=a5`
  (intentional, additive, lock/history-safe).
- Recovery state machine, failure-boundary matrix, quarantine procedure, and
  A7.4 fencing notes live in `docs/deployment-audit.md` (A7.2 section).
- Live activation remains gated on `//go:build integration` Postgres coverage
  (`internal/medlog/integration.sh`, migrations through `000028`) plus A7.4
  cutover — this PR does not enable the MedLog writer on any live site.

## Prediction → activation lineage (A7.3)

A version string or image digest can be reused after rollback. Reading the
current registration when a result is logged would mislabel an older inference.
A7.3 therefore stamps every successful registration switch with a distinct
**activation identity** and binds each clinical execution to the activation that
was live when the backend selected the container.

### Trusted activation on registration switch

- Minted inside the Firestore registration compare-and-swap (never by the
  caller). Fields: `activation_id`, `activation_seq` (monotonic per
  registration), `operation_id`, `generation`, exact image digest, model /
  version, catalog version id.
- A failed upgrade that restores an earlier image within the same operation
  mints a **new** activation (even when the digest matches a prior one) and
  records `restored_from_activation_id`. The failed candidate is never treated
  as the active image.
- History is written to the registration's `activations` Firestore
  subcollection and mirrored to Postgres `model_deployment_activations`
  (migration `000029`). Pending targets and failed attempts are not activations.

### Immutable execution binding

When api-pacs selects the container it resolves the server-side
`ActiveDeployment` (including activation fields) and copies allowlisted keys
into MedLog `Source.Local`:

| Local key | Meaning |
|---|---|
| `x-activation_id` / `x-activation_seq` | Trusted activation identity |
| `x-activation_provenance` | `trusted` or explicit `unknown` |
| `x-registration_id` | Registration that owns the activation |
| `x-image_digest` | Exact digest at selection time |
| `x-operation_id` / `x-generation` / `x-catalog_version_id` | Optional supporting identity |

Caller-supplied `X-PACS-Deployment` activation fields are never trusted as
evidence. An empty expected `activationId` (older study-service) is accepted
when other pin fields match; the server-resolved activation is what is logged.
A non-empty forged activation that does not match the live registration is
rejected (`InferenceUpgradeConflict`).

### Propagation across prediction paths

| Path | Run id | Binding |
|---|---|---|
| Direct `/predict` | `predict-<uuid>` | Resolved at container select; start + finish share the snapshot |
| Internal gateway | `gw-<uuid>` (child of study-service / parent run) | Resolved after pin / name resolution; gateway-call stays out of clinical run counts |
| Ingestion job attempt | job id | Bound at study-service dispatch into `ingestion_processing_job_activations`; terminal `human-output` merges `local` from the latest attempt (parent → start) |

Retries that legitimately select a different container append a new attempt
binding. Shadow / candidate health probes never call `Predict` and never mint
clinical MedLog runs. Clinical `run_id`, `event_id`, and `parent_event_id`
semantics are unchanged. Pseudonymization remains as for all MedLog clinical
events — no raw study/patient identifiers, PHI, DICOM UIDs, or secrets.

### Authorized historical lookup

Under `models.read` (tenant from the authenticated principal):

- `GET /v1/inference/model/prediction-activation?runId=<run>` — additive
  projection from MedLog evidence to activation history.
- `GET /v1/inference/model/{ID}/activations/{activationID}` — registration-
  scoped activation record.

Wrong-scope and missing ids both return `MissingRecord` (404) without
disclosing existence. Legacy / unmanaged runs return
`provenance: "unknown"` and never invent an activation. Sealed history is not
rewritten. Older clients that omit activation fields remain compatible.

### Synthetic field-level trace

```
activation A: id=act-aaaa… seq=1 digest=sha256:v1 operation=op-1
activation B: id=act-bbbb… seq=2 digest=sha256:v2 operation=op-2
activation C: id=act-cccc… seq=3 digest=sha256:v1 operation=op-3
              restored_from_activation_id=act-aaaa…

predict-run-1  → x-activation_id=act-aaaa…  (started under A; finishes after B → still A)
gw-run-2       → x-activation_id=act-bbbb…  parent=ss:job-7
ingestion job-9 attempt=1 → activation act-cccc… (terminal human-output local)
```

### Consumers (C4 / C7 / C8 / D5)

- **C4 / C7** can filter clinical usage by `x-activation_id` without treating
  gateway-call children as separate runs.
- **C8** recall / reprocessing can refuse to attribute a result to "latest"
  and must follow the stored activation (including after rollback).
- **D5** CardioAgent / study-service keep sending clinical events unchanged;
  remote intake still cannot mint `x-activation_*`. They consume the lookup
  APIs or sealed `x-*` fields — they do not schedule, recall, or reprocess
  here.

### Migration `000029`

Additive side tables only (`model_deployment_activations`,
`ingestion_processing_job_activations`). Does not alter
`ingestion_processing_jobs` columns (SELECT * compatibility). Replaces the
job trigger function so terminal outputs carry the latest attempt binding.
Downgrade restores the prior trigger body and drops the side tables without
rewriting sealed documents.

`DEPLOYMENT_AUDIT_WRITER` remains default **`a5`**. A7.3 does not activate the
MedLog deployment writer.

## A7.4 initial MedLog deployment cutover

Database fence (migration `000030`): single-site cutover; A5 inserts are fenced
when **any effective** gate is non-`inactive` (Go `AssertWriterAllowed` + DB
trigger, including stale replicas with a different explicit `PACS_SITE_ID`).
Expired `quiescing` (`quiesce_expires_at <= clock_timestamp()`) is treated as
inactive for fences/`AnyNonInactiveGate`; `active` and `rollback_review` never
expire. MedLog deployment outbox **and** intent inserts require exactly one
matching `active` gate and a **canonical** `site_id` (reject
uppercase/whitespace; never rewrite `NEW.site_id`). Triggers/Go mutations take
`__sites__` then per-site advisory locks then `FOR SHARE`.

In-flight A5 `Start` uses `deployment_audit_admission` leases from
permission+admit through durable initial audit (or abort). `BeginQuiesce` /
`Activate` refuse with `CUTOVER_ADMISSION_IN_FLIGHT` while an unexpired open
admission exists, so Firestore cannot be created after cutover without an
audit trail. **Pre-A7.4 replicas that never call Admit cannot participate in
application-level admission** — drain and stop those binaries before quiesce/
activate; DB insert triggers still fence their A5/MedLog writes once the gate
is non-inactive, but they cannot hold an admission lease.

Preflight verifies enabled fence triggers, UNION of **all** sealed outbox
tenants (`hash IS NOT NULL`, clinical + deployment) with chain heads (no
32-tenant cap), and both chain inconsistency directions under
`REPEATABLE READ`. Preflight/`GateSnapshot` use read-only `PeekGate` (no
expiry `UPDATE`). History skips unsealed/rejected rows and caps pages below
the earliest pending seq; unset `PACS_SITE_ID` keeps A5 history only while
every gate is effectively `inactive`, otherwise fail-closed to MedLog. A5
forwarder retires on any durable `active`/`rollback_review` in the DB, never
from env=`medlog` alone. Downgrade holds `__sites__` and is refused while
cutover is non-`inactive`, open admissions remain, or MedLog deployment
evidence remains. Disposable Postgres: loopback +
`MEDLOG_IT_ALLOW_DESTRUCTIVE=1` + marker table; inherited DSNs must already be
marked (`MEDLOG_IT_PROVISION_MARKER=1` only for harness/CI empty containers).

A7.4 finalizes MedLog as the authoritative **new** deployment audit writer for
sites whose A5 outbox/chain are verified empty. It does **not** import or replay
historical A5 events. Clinical MedLog processing is unchanged.

### Contract

| Concern | Behaviour |
|---|---|
| Default writer | `DEPLOYMENT_AUDIT_WRITER=a5` until an explicit per-site gate |
| Gate table | migration `000030` `deployment_audit_cutover` |
| Preflight | read-only A5 emptiness + MedLog schema/v3/local durability/chain/intents |
| Activation | quiesce → recheck → `active` → set env `medlog` → restart |
| History API | A5 reader before cutover; MedLog deployment rows after (same JSON contract) |
| Clinical totals | still exclude `event_type=deployment` |
| A5 forwarder | retired when writer=`medlog` or gate is `active` / `rollback_review` |
| ES downtime | local history + durable auditing continue |

Operator commands (authorized sites only; live verification pending #851):

```text
api-pacs deployment-audit-preflight
api-pacs deployment-audit-cutover quiesce|activate|abort|rollback [token]
```

See `docs/deployment-audit.md` for the redacted preflight example, failure
matrix, monitoring, rollback, and blocked-site escalation path.

### Rollback (data-preserving)

- Abort/quiesce before activation restores `inactive` and A5.
- After MedLog deployment rows exist, rollback enters `rollback_review` and
  blocks mutations rather than enabling a second writer.
- Downgrade of `000030` drops only the cutover table; sealed MedLog and A5
  evidence remain.
