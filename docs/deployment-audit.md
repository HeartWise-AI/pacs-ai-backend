# Deployment audit (A5)

Append-only deployment evidence for model activations, denials, cancellations,
cleanup warnings and unknown host changes. Progress SSE snapshots remain
separate: a reconnect never duplicates audit rows.

## Schema (`pacs-ai-deployment-audit/1`)

Each sealed document carries:

| Field | Meaning |
|---|---|
| `eventId` | Stable UUID; sink ingest is idempotent on this id |
| `siteId` | Trusted site identity from `PACS_SITE_ID` (or `unknown`) |
| `tenantId` | Tenant scope |
| `operationId` | Deployment operation id, or a synthetic id for denials/host observations |
| `operationSeq` | Per-operation monotonic order |
| `kind` | `deployment.transition`, `deployment.denied`, `deployment.cancelled`, `deployment.cleanup_warning`, `host.unknown_change` |
| `registrationId` | Local model registration id |
| `reasonCode`, `stage`, `outcome` | Coded values only (free text is rejected/redacted) |
| `occurredAt` | UTC event time |
| `attribution` | requesting human, agent, effective principal, approver, delegated human, origin |
| `source` / `target` | Digests, container and catalog ids — no patient or DICOM study identifiers |
| `chain` | Per-site hash chain (`seq`, `prevHash`, `hash`) |

Origin values: `authenticated`, `agent`, `automatic`, `external`, `unknown`.
Missing actor fields are left empty; origin is recorded honestly as `unknown`
rather than invented. Attribution is copied from `identity.Principal` only —
request-supplied actor fields are ignored.

`reasonCode` is allowlisted (API error codes such as `FORBIDDEN_ACCESS`) or
collapsed to `DENIED` / `redacted`. Free-text denial strings are not stored.

## Local durability and forwarding

1. PostgreSQL migration `000024` creates `deployment_audit_outbox` (append-only
   triggers refuse payload updates and deletes) and `deployment_audit_chain`.
2. `OperationManager` fails closed: missing or unavailable local audit blocks
   new starts (including when Postgres is not configured). A failure after
   create marks the operation failed and releases the deployment lock.
   Attribution fields are stored on the durable operation record.
   In-flight transitions always attempt append so a recovered outbox clears the
   unavailable latch; terminal audit is retried without replaying Firestore
   updates (idempotent on `(operation_id, operation_seq)`).
3. Chain append seeds `deployment_audit_chain` then `SELECT … FOR UPDATE` so the
   first event for a site is locked. Unique violations on `event_id` /
   `operation_seq` are idempotent; `site_chain_key` is a conflict to retry.
4. `deploymentaudit.Worker` ships sealed JSON to Elasticsearch index
   `deployment-audit-events` with `CreateDocument` (idempotent replay).
5. A temporary sink outage leaves rows unshipped (`attempts` / `last_error`);
   local history remains queryable. Shipping metadata updates are the only
   allowed mutations.

Disable the forwarder with `DEPLOYMENT_AUDIT_WORKER=false`.

## Outcomes wired in this change

| Outcome | When |
|---|---|
| `deployment.denied` | Authorization failures before start and queued-actor re-check failures on deploy/rollback/move |
| `deployment.cancelled` | Interrupted operations closed at API restart |
| `deployment.cleanup_warning` | Terminal completion that retained a cleanup warning |
| `host.unknown_change` | ResolveActive GetContainerInfo not-found for a modern registration (`ErrActiveContainerMissing` only) |

## Verifying the chain

`deploymentaudit.VerifyDocuments` checks sealed documents ordered by
`chain.seq`:

1. The first document's `chain.prevHash` must be the genesis value (64 zero hex
   digits).
2. Each later document's `prevHash` must equal the previous document's `hash`,
   and `seq` must increase by one.
3. Each document's `hash` must equal the SHA-256 of the canonical sealed bytes.

**Known limitation — missing tail anchor:** verification does not prove that the
last document is the current tip of the durable chain. There is no check
against `deployment_audit_chain.last_hash` / `last_seq`, so a truncated export
that ends on a valid prefix still verifies. Operators comparing offline exports
to the live tip should also read the chain table (or a future anchored verify
API).

## Emergency access (deferred)

Break-glass emergency grants are **not** implemented in this repository yet.
Real MFA verification, pager/ticket alerting and independently protected grant
storage are operator-owned and are not available as production-grade wiring
here. Prefer keeping emergency access out of api-pacs until those dependencies
exist; do not ship a log-only alerter as if it were incident response.

## History API

`GET /api/v1/inference/model/deployment-audit?cursor=&limit=`

Requires `models.read` (or legacy `models.manage`) and the authenticated tenant.
`limit` is capped at 200. Returns sealed documents with a stable numeric cursor.
Invalid cursors return 400; store failures return 503. Cross-tenant reads are
empty. D1 can link each row to
`/model/{registrationId}/deployments/{operationId}`.

## Retention and cutover template

Agree with each site before enforcement:

- Local outbox retention (proposal: match clinical audit period; shipping does
  not delete rows)
- Elasticsearch ILM for `deployment-audit-events`
- Whether `PACS_SITE_ID` is the hospital short name or a stable UUID

Cutover:

1. Apply migration `000024`.
2. Set `PACS_SITE_ID`.
3. Grant the api-pacs Elasticsearch role create rights on `deployment-audit-events`.
4. Restart api-pacs; confirm worker logs and a synthetic deploy produces one
   outbox row and one indexed document.
5. Keep predecessor cleanup unrelated — audit retention is independent.

## Redaction

Allowlisted fields only. Reason/stage/outcome codes matching secret or DICOM UID
patterns become `redacted`. DICOM-like matching covers UUID-root UIDs
(`2.25.<decimal>`) and longer ISO OIDs with root `0`–`2` and at least four
further arcs, so dotted versions such as `2026.12.17.10.30` do not block
mutations.
Documents that still contain secret-like text after construction are rejected
and block the mutation.

## Limitations and follow-ups (not implemented here)

- **Denial coverage:** denials are audited on the deploy / rollback / move path
  only; other authorization failures elsewhere in the API are not mirrored into
  the outbox yet.
- **Non-terminal audit gap (A5 path):** if a non-terminal stage persist fails on
  audit after the Firestore update succeeded, the deploy aborts and that
  `operation_seq` has no audit row. There is no backfill of the missing
  transition on the A5 writer. The optional MedLog writer (A7.2) closes this
  gap with durable intents and reconciliation — see below.
- **Terminal audit exhaustion (A5 path):** if terminal audit retries exhaust after
  the terminal Firestore update succeeded, the per-model lock is released without
  an audit row for that terminal sequence on the A5 writer. MedLog writer
  reconciliation appends the missing sealed fact without replaying Docker.
- **Forwarder head-of-line blocking:** a persistently failing earliest unshipped
  row blocks later rows; there is no backlog depth metric or skip/poison policy.
- **TRUNCATE / REVOKE hardening:** migration triggers block UPDATE/DELETE of
  payloads, but a superuser `TRUNCATE` or revoked least-privilege role set is
  outside this change.
- **Dedicated audit-read permission:** history currently reuses `models.read` /
  `models.manage`; a narrower audit-only permission is deferred.
- **ApproverID:** the field exists on the schema and operation snapshot but is
  not populated by any approval workflow yet.

## A7.2 MedLog writer recovery (optional, off by default)

A7.2 adds an optional MedLog deployment writer behind an explicit selection
(`DEPLOYMENT_AUDIT_WRITER=medlog`). **A5 remains the default.** There is no
silent fallback between writers. Do not activate the MedLog writer on any live
site until A7.1 integration coverage has run and A7.4 gates the cutover.

PostgreSQL and Firestore cannot share a transaction. The MedLog writer therefore
persists a validated **local durable intent** before any Firestore mutation or
Docker/routing side effect, then reconciles interrupted writes by appending
audit evidence only (never repeating Docker, route changes, or inference).

### Recovery state machine

States are per logical fact keyed by
`(site_id, tenant_id, operation_id, operation_seq, fact_kind)`:

| State | Meaning |
|---|---|
| `intent_persisted` | Validated draft + digest durable in PostgreSQL; mutation not yet attempted |
| `firestore_committed` | Firestore succession write observed as committed |
| `firestore_aborted` | Mutation refused or rolled back before commit |
| `firestore_uncertain` | Mutation outcome unknown after a crash/timeout; unsafe continuation blocked for this operation |
| `medlog_appended` | Sealed (or ready-to-seal) MedLog outbox row present for this fact |
| `acknowledged` | Intent closed; local durability complete (ES shipping is independent) |
| `quarantined` | Conflicting replay (same fact key, different payload digest) or rejected sealing that needs operator resolution |

Terminal success for a committed transition is `acknowledged` with
`fact_kind=committed`. Aborted intents never become successful deployments:
they append a `rejected` outbox fact, then **retire** the intent onto
`fact_kind=rejected` / `acknowledged` so the committed fact key is freed for
later legitimate transitions. Uncertain outcomes stay visible as
`firestore_uncertain` until a transition-specific receipt proves commit or
abort.

Commit proof is an immutable Firestore receipt under
`transition_receipts/{sequence}` written atomically with the operation
mutation. The receipt and the local intent share one **canonical**
`transition_digest` prepared before mutation (operation_id, tenant_id,
sequence, registration_id, status, stage, reason, requested and active image
digests). `operation.Sequence >= intent.OperationSeq` alone is never enough;
candidate digest guessing is forbidden.

Active writers hold an ownership lease (`owner_id`, `lease_expires_at`,
`fencing_token`) on the intent. Recovery never aborts while the lease is
valid. Claiming recovery ownership after expiry bumps `fencing_token`
monotonically and returns the claimed row atomically; retry/exhaustion/CAS/
quarantine use only that claimed ownership — workers never reload and adopt
another worker's fencing credentials. Lease renewal keeps long mutations live
without yielding ownership. Sealed outbox evidence uses distinct deterministic
event IDs per fact kind (`DeploymentEvidenceEventID(intent.EventID, factKind)`),
so durable `uncertain` evidence never collides with a later `committed` or
`rejected` resolution for the same intent. Multiple aborted attempts at one
sequence use distinct `attempt_id` values (migration `000028`) so
rejected/uncertain outbox rows keep attempt-scoped dedupe keys and digests
without weakening the single committed fact per sequence.

Bounded recovery retries use `retry_count` / `next_retry_at` / `max_retries`
with backoff. A lifecycle-owned background recovery loop (MedLog writer only)
reconciles expired leases and due retries without requiring another API
restart; passes are single-flight and never replay Docker, routing, or
inference. Interrupt decisions skipped at startup because audit was blocking
are remembered and resumed only after that operation's audit resolves —
healthy live deployments are not periodically interrupted. Exhausted intents
become operator-visible (`RETRIES_EXHAUSTED`) and stay blocked without
starving other work. Firestore receipts are also written under
`DEPLOYMENT_AUDIT_WRITER=a5`: they are additive commit proofs and do not alter
A5 outbox rows, locks, or legacy audit history.

### Transition matrix

| From | Trigger | To |
|---|---|---|
| (none) | `PrepareTransition` validates + inserts intent | `intent_persisted` |
| `intent_persisted` | Firestore create/update succeeds (receipt present) | `firestore_committed` |
| `intent_persisted` | Firestore create/update fails closed | `firestore_aborted` → retire to `acknowledged` + `fact_kind=rejected` |
| `intent_persisted` | Crash/timeout; receipt not proven | `firestore_uncertain` |
| `intent_persisted` (correlation denial/host) | reconcile | append **original** fact (never invent rejection) → `acknowledged` |
| `firestore_committed` | MedLog outbox append (digest-verified) | `medlog_appended` |
| `medlog_appended` | CAS ack of intent | `acknowledged` |
| any pre-ack | Same fact key or outbox digest mismatch | `quarantined` (CAS; never auto-overwrite) |
| `quarantined` | Operator resolution (A7.4 / runbook) | remains quarantined until cleared |

Identical replay (same event id or same fact key + same digest) is success and
does not advance a second row. Out-of-order delivery for one operation is
rejected by `ValidateOperationOrder`; other tenants/operations continue.
Automatic recovery is site-scoped, paginated, excludes quarantines, and uses
CAS so stale workers cannot overwrite acknowledgement or quarantine.

### Failure-boundary matrix

| Boundary | Symptom | Local evidence | Mutation / Docker | Operator action |
|---|---|---|---|---|
| Before intent | Prepare fails (DB down, validation) | no intent | refuse new mutation; **zero** Docker calls | restore Postgres; retry Start |
| After intent / before Firestore | process dies | `intent_persisted` | no FS change | reconcile aborts + retires (`rejected`); safe to retry |
| After Firestore / before MedLog append | process dies | receipt proves intended transition | FS advanced; no Docker replay | reconcile **appends** MedLog once |
| Lost terminal FS response + retry conflict | timeout then conflict | receipt + operation match intended digest | treat as success; **no** false rejection | none if proof holds; else keep uncertain |
| After MedLog append / before ack | process dies | outbox row + `medlog_appended` | none | reconcile acknowledges via CAS |
| Terminal-event retries exhausted | RecordTransition still failing | intent + FS terminal | lock may release; recovery work remains visible | reconcile appends; never report false success |
| Local write failure | `RequireAvailable` fails | latch / health check | refuse Start; in-flight still attempts append | restore local durability |
| Rejected sealing / validation | worker sets `rejected_at` or quarantine | coded error only | no overwrite | fix payload producer; resolve quarantine |
| Uncertain Firestore outcome | `firestore_uncertain` | visible intent | block unsafe continuation of **that** operation; skip interrupt/ingestion | re-read receipt; resolve to committed or aborted |
| Conflicting replay | digest mismatch on fact key / outbox | `quarantined` + metrics | unrelated tenants/sites continue | operator resolution path |
| Systemic recovery failure (DB down / list fail) | `ErrSystemicRecovery` | health check | startup fatals | restore Postgres |
| Isolated per-op recovery failure | joined non-systemic errors | open/uncertain intents | startup continues; unsafe ops stay blocked | reconcile those ops |
| Remote Elasticsearch backlog | ship attempts fail | sealed local outbox | deployments still succeed | restore ES; exactly-one delivery on retry |

### Unit-tested vs integration coverage

| Behavior | Coverage |
|---|---|
| State machine, idempotent append, conflicting replay quarantine, fail-closed Start, ES-down still durable locally, scenario matrix (denial/cancel/cleanup/host/rollback/auth/SSE), named SQL `CAST` + `sqlx.Named` | Unit tests (synthetic fixtures) |
| Migration `000026` constraints, live intent/outbox uniqueness, worker seal of deployment rows, `TestMedLogEndToEnd` isolation | `//go:build integration` via `internal/medlog/integration.sh` — **pending CI execution** before any live activation of the MedLog writer (same gate as A7.1) |

### Operator recovery and quarantine

1. List **actionable** intents for the configured site (paginated by
   `updated_at, intent_id`): `state NOT IN ('acknowledged','quarantined')`.
   Quarantines are operator-only and must not starve automatic work.
2. For `intent_persisted` without a matching `transition_receipts/{seq}` and
   with Firestore sequence still below the intent seq → abort + retire
   (`rejected`); do not invent a committed fact.
3. For `firestore_committed` / receipt-proven transition → reconcile
   (append-only, verify outbox digest).
4. For `firestore_uncertain` → re-read the receipt; never guess from sequence
   alone. Leave the intent visible until committed or aborted is proven.
5. For correlation denials/host observations → recover the original validated
   fact identity and meaning; never invent FAILED/rejected.
6. For `quarantined` → compare digests; never overwrite. Record a non-sensitive
   metric (`medlog_deployment_quarantine_metrics`) and resolve via operator
   procedure (A7.4 may automate fencing; A7.2 only surfaces the conflict).
7. Error strings use allowlisted codes only — never rejected raw input, PHI,
   secrets, or free-text upstream errors (`%q` / `%s` / `%v` of untrusted text
   forbidden in validation/audit/recovery errors).

## A7.4 initial cutover (empty-A5 sites only)

A7.4 enables an **explicit per-site** first activation of
`DEPLOYMENT_AUDIT_WRITER=medlog` when A5 history is verified empty. Historical
A5 import, replay, batch migration, and cross-store deduplication are **out of
scope**. If any A5 evidence exists or cannot be ruled out, block the switch and
escalate under [#851](https://github.com/HeartWise-AI/pacs-ai-backend/issues/851).
Clinical MedLog history stays intact; only the redundant A5 forwarder is retired
after a verified cutover.

`DEPLOYMENT_AUDIT_WRITER` remains default **`a5`** until an operator completes
the gate below. There is no automatic switch, dual write, or silent fallback.

### Migration `000030`

Additive table `deployment_audit_cutover` (site_id, generation, state:
`inactive` | `quiescing` | `active` | `rollback_review`) plus **database-level
writer fences**:

- Single-site DB: at most one non-`inactive` gate row.
- `BEFORE INSERT` on `deployment_audit_outbox` raises `A5_WRITER_FENCED` when
  **any** gate is non-`inactive` (blocks blank/`unknown` and wrong explicit
  `site_id` from stale replicas).
- `BEFORE INSERT` on `medlog_outbox` (`event_type='deployment'`) and
  `medlog_deployment_intents` raises `MEDLOG_WRITER_FENCED` unless there is
  exactly one `active` gate whose normalized `site_id` matches the insert.

These triggers hold against stale/pre-A7.4 binaries that never call the Go
fence. MedLog deployment/intent inserts must use **canonical** `site_id`
(`lower(btrim(site_id))`, not blank/`unknown`); the trigger rejects
noncanonical spelling rather than rewriting `NEW.site_id` (sealed payload
identity stays consistent). Gate rows themselves are constrained to canonical
`site_id`. Lock order is deadlock-free: `pg_advisory_xact_lock(__sites__)`, then
per-site advisory, then `SELECT … FOR SHARE` on the gate row so Activate/Clear
wait for in-flight inserts (and inserts wait for gate transitions).

**In-flight A5 `Start` vs `BeginQuiesce`/`Activate`:** post-A7.4 binaries record
a short-lived row in `deployment_audit_admission` after permission validation and
before Firestore create, then complete/abort the lease after the durable initial
audit (or safe failure). `BeginQuiesce`/`Activate` take `__sites__` and refuse
with `CUTOVER_ADMISSION_IN_FLIGHT` while any unexpired open admission exists.
If quiesce wins first, `Start` fails at `RequireAvailable`/`Admit` with zero
Firestore creates and zero A5/MedLog writes. DB insert triggers remain the
backstop for append races (`A5_WRITER_FENCED` / `A5_NOT_READY`).

**Pre-A7.4 replica limitation:** binaries that never call Admit cannot hold an
admission lease. Drain and stop those replicas before cutover; once the gate is
`quiescing`/`active`/`rollback_review`, their A5/MedLog inserts are still fenced
by triggers, but they cannot participate in application-level Start admission.

Go `AssertWriterAllowed` for A5 refuses whenever **any effective** gate is
non-`inactive` (expired `quiescing` does not count; `active`/`rollback_review`
never expire), including a stale replica with a different explicit
`PACS_SITE_ID`, and fails closed on DB errors (only a confirmed missing cutover
table is treated as pre-`000030`). `Activate` rechecks
`quiesce_expires_at > clock_timestamp()` after advisory locks so a waiter cannot
activate an expired token. `BeginQuiesce`/`Activate` recheck A5 emptiness (all
sites) inside the same locked transaction. Downgrade takes the `__sites__`
advisory lock and refuses while any gate is non-`inactive`, open admissions
remain, or MedLog deployment evidence/unresolved intents remain; otherwise it
drops only the cutover/admission tables and fences. Disposable `cutover_pg`
tests require loopback DSN + `MEDLOG_IT_ALLOW_DESTRUCTIVE=1` +
`cutover_pg_disposable_marker` (marker auto-provision only for harness/CI with
`MEDLOG_IT_PROVISION_MARKER=1`, never on inherited DSNs).

### Read-only preflight

```text
api-pacs deployment-audit-preflight
```

Uses a PostgreSQL `REPEATABLE READ`, `READ ONLY` transaction over
`deployment_audit_outbox` and `deployment_audit_chain` (migration `000024`) plus
MedLog readiness checks so all counts share one snapshot. Zero writes
(including no quiesce-expiry `UPDATE`; expired quiesce is reported via a
read-only `PeekGate` view). Blockers
include missing schema, empty/unknown site (`SITE_REQUIRED`), any A5 outbox or
chain evidence for a **different** site (`A5_OTHER_SITE_EVIDENCE` — history
cannot be ruled out), multi-site ambiguity (`SITE_AMBIGUOUS`), inaccessible
store, any outbox row for the selected site, advanced or inconsistent chain
heads, MedLog schema/durability/v3 reader/chain/unresolved-intent failures, and
unsafe writer/gate mixes. Tenant chain verification paginates through **all**
tenants.

Redacted example (ready site):

```json
{
  "ready": true,
  "reasonCodes": ["READY"],
  "a5": {
    "ready": true,
    "reasonCodes": ["READY"],
    "outboxRows": 0,
    "pendingShipRows": 0,
    "unsealedRows": 0,
    "chainRows": 0,
    "advancedChainRows": 0,
    "inconsistentChains": 0,
    "otherSiteEvidence": 0,
    "schemaPresent": true,
    "siteScoped": true
  },
  "medlog": {
    "schemaPresent": true,
    "localDurable": true,
    "v3ReaderOk": true,
    "unresolvedIntents": 0,
    "tenantsVerified": 2,
    "chainOk": true
  },
  "gateState": "inactive",
  "generation": 0,
  "writerMode": "a5"
}
```

### Explicit activation steps

Live site execution remains pending under #851. On an authorized site:

1. Apply migrations through `000030`. Deploy builds that understand MedLog `/3`
   and this cutover gate.
2. Confirm `PACS_SITE_ID` (required for cutover) and `DEPLOYMENT_AUDIT_WRITER=a5`.
   Existing A5 deployments without `PACS_SITE_ID` keep working while the gate is
   inactive; only preflight/activation require an explicit site ID.
3. Run `deployment-audit-preflight` until `ready=true`.
4. Quiesce mutations: `deployment-audit-cutover quiesce` (prints a token).
   Stale A5 writers refuse new Starts/appends while `quiescing` (Go fence + DB
   trigger).
5. Activate under protection: `deployment-audit-cutover activate <token>`.
   Rechecks A5 emptiness + MedLog readiness; bumps `generation`; state=`active`.
6. Set `DEPLOYMENT_AUDIT_WRITER=medlog` on one host at a time and restart.
   MedLog accepts deployments only while the gate is `active`. The A5
   Elasticsearch forwarder is not started. Clinical MedLog workers keep running.
7. Confirm history: `GET /api/v1/inference/model/deployment-audit` serves MedLog
   deployment facts in the A5 response contract when the durable gate is
   `active` or `rollback_review` (even if env was reverted to `a5`). Clinical
   totals unchanged. History is tenant-scoped like A5; when `PACS_SITE_ID` is
   set the MedLog reader also filters by site.
8. Abort before step 5 with `deployment-audit-cutover abort <token>` if needed.
   **Expired quiesce** returns to `inactive` automatically (never auto-activates)
   and may be aborted without the original token
   (`deployment-audit-cutover abort` with no token). Unexpired quiesce still
   requires the quiesce token.

### Failure matrix

| Symptom | Local evidence | Mutations | Operator action |
|---|---|---|---|
| Preflight not ready | reason codes only | mode unchanged | fix schema/site/A5 evidence; escalate #851 if A5 nonempty |
| Other-site A5 evidence | `A5_OTHER_SITE_EVIDENCE` | mode unchanged | confirm `PACS_SITE_ID`; escalate #851 |
| Late A5 write during quiesce | DB trigger `A5_WRITER_FENCED` and/or activate recheck fails | stay quiescing / abort | abort; investigate writer still appending |
| Concurrent quiesce/activate | conditional `UPDATE` zero rows | `QUIESCE_CONFLICT` | use winning token or abort |
| MedLog selected, gate inactive | Start refused | blocked | complete activation first |
| A5 selected, gate active | Start refused (`WRITER_FENCED` / trigger) | blocked | finish MedLog cutover or authorized rollback |
| Quiesce TTL expired | gate → `inactive` | A5 resumes | re-run preflight/quiesce if still cutting over |
| Local durability down | latch / health fail | new Starts refused | restore Postgres |
| ES down | local outbox durable | deployments continue | restore ES; history remains local |
| Quarantined or `RETRIES_EXHAUSTED` intents | `MEDLOG_UNRESOLVED_INTEGRITY` | cutover/rollback blocked | resolve or acknowledge intents explicitly |
| Rollback after MedLog events or unresolved intents | `rollback_review` | both writers blocked | operator review; never enable a second writer |

### Monitoring

- Gate state / generation via cutover CLI JSON (no identifiers in preflight).
- MedLog unresolved intents and quarantine metrics (A7.2).
- A5 forwarder log line `A5 forwarder retired` after cutover.
- History API 200 locally even when Elasticsearch is unavailable.

### Rollback

- **Before activation / during quiesce:** `abort` or `rollback` → `inactive`; A5 resumes.
- **Expired quiesce:** returns to `inactive` without the original token; never auto-activates.
- **After activate, zero MedLog deployment rows and no actionable intents:** `rollback`
  clears to `inactive` in one atomic statement (emptiness checked in the same
  `UPDATE … WHERE NOT EXISTS …`).
- **After MedLog has accepted events or unresolved intents remain:** `rollback`
  enters `rollback_review`, stops deployment mutations, preserves all audit
  evidence. Do **not** set a second writer as a recovery shortcut. Switching env
  back to `a5` does not delete MedLog rows or hide MedLog history while the gate
  is `active`/`rollback_review`; a history split requires operator review under #851.

### Blocked-site escalation

If preflight reports `A5_OUTBOX_NONEMPTY`, `A5_CHAIN_EVIDENCE`,
`A5_CHAIN_INCONSISTENT`, `A5_OTHER_SITE_EVIDENCE`, `SITE_AMBIGUOUS`,
`SITE_REQUIRED`, or `STORE_INACCESSIBLE`, leave the site on `a5`, preserve
evidence, and open / update the site checklist under #851. Do not invent
historical imports in this change.
