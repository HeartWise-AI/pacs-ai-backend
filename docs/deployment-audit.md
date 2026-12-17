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

## Local durability and forwarding

1. PostgreSQL migration `000024` creates `deployment_audit_outbox` (append-only
   triggers refuse payload updates and deletes) and `deployment_audit_chain`.
2. `OperationManager` fails closed: missing or unavailable local audit blocks
   new starts (including when Postgres is not configured). A failure after
   create marks the operation failed and releases the deployment lock.
   Attribution fields are stored on the durable operation record.
3. `deploymentaudit.Worker` ships sealed JSON to Elasticsearch index
   `deployment-audit-events` with `CreateDocument` (idempotent replay).
4. A temporary sink outage leaves rows unshipped (`attempts` / `last_error`);
   local history remains queryable. Shipping metadata updates are the only
   allowed mutations.

Disable the forwarder with `DEPLOYMENT_AUDIT_WORKER=false`.

## Outcomes wired in this change

| Outcome | When |
|---|---|
| `deployment.denied` | Authorization failures before start and queued-actor re-check failures |
| `deployment.cancelled` | Interrupted operations closed at API restart |
| `deployment.cleanup_warning` | Terminal completion that retained a cleanup warning |
| `host.unknown_change` | Upgrade failure when the host reports the container as not found |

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
Cross-tenant reads are empty. D1 can link each row to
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
patterns become `redacted`. Documents that still contain secret-like text after
construction are rejected and block the mutation.
