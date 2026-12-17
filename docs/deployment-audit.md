# Deployment audit and emergency access (A5)

Append-only deployment evidence for model activations, denials, unknown host
changes and break-glass access. Progress SSE snapshots remain separate: a
reconnect never duplicates audit rows.

## Schema (`pacs-ai-deployment-audit/1`)

Each sealed document carries:

| Field | Meaning |
|---|---|
| `eventId` | Stable UUID; sink ingest is idempotent on this id |
| `siteId` | Trusted site identity from `PACS_SITE_ID` (or `unknown`) |
| `tenantId` | Tenant scope |
| `operationId` | Deployment operation id, or a synthetic id for denials/emergency |
| `operationSeq` | Per-operation monotonic order |
| `kind` | `deployment.transition`, `deployment.denied`, `host.unknown_change`, `emergency.*` |
| `registrationId` | Local model registration id |
| `reasonCode`, `stage`, `outcome` | Coded values only (free text is rejected/redacted) |
| `occurredAt` | UTC event time |
| `attribution` | requesting human, agent, effective principal, approver, delegated human, origin |
| `source` / `target` | Digests, container and catalog ids — no patient or DICOM study identifiers |
| `chain` | Per-site hash chain (`seq`, `prevHash`, `hash`) |

Origin values: `authenticated`, `agent`, `automatic`, `emergency`, `external`, `unknown`.
Missing actor fields are left empty; origin is recorded honestly as `unknown`
rather than invented.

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

## Emergency access (code vs infra)

In scope for this repository:

- MFA verified flag required before a grant
- Mandatory expiry
- Immediate alert callback (default: process log)
- Audit events for denied, granted, used and expired grants

Operator-owned (not deployed by this change): identity-provider MFA enrollment,
pager/ticket routing, independently protected Elasticsearch credentials and
retention policy agreement with each site.

## History API

`GET /api/v1/inference/model/deployment-audit?cursor=&limit=`

Requires the existing models-manage permission and the authenticated tenant.
Returns sealed documents with a stable numeric cursor. Cross-tenant reads are
empty. D1 can link each row to `/model/{registrationId}/deployments/{operationId}`.

## Retention and cutover template

Agree with each site before enforcement:

- Local outbox retention (proposal: match clinical audit period; shipping does
  not delete rows)
- Elasticsearch ILM for `deployment-audit-events`
- Alert destination for emergency grants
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
