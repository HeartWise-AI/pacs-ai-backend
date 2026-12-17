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
- **Non-terminal audit gap:** if a non-terminal stage persist fails on audit after
  the Firestore update succeeded, the deploy aborts and that `operation_seq` has
  no audit row. There is no backfill of the missing transition.
- **Terminal audit exhaustion:** if terminal audit retries exhaust after the
  terminal Firestore update succeeded, the per-model lock is released without an
  audit row for that terminal sequence; there is no automatic backfill (follow-up).
- **Forwarder head-of-line blocking:** a persistently failing earliest unshipped
  row blocks later rows; there is no backlog depth metric or skip/poison policy.
- **TRUNCATE / REVOKE hardening:** migration triggers block UPDATE/DELETE of
  payloads, but a superuser `TRUNCATE` or revoked least-privilege role set is
  outside this change.
- **Dedicated audit-read permission:** history currently reuses `models.read` /
  `models.manage`; a narrower audit-only permission is deferred.
- **ApproverID:** the field exists on the schema and operation snapshot but is
  not populated by any approval workflow yet.
