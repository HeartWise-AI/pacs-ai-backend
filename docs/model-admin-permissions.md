# Model administration permissions (A3)

Least-privilege split of the former `models.manage` capability. Permission
names are permanent once shipped (Firestore custom roles and the viewer catalog).

## Permission matrix

| Permission | Allows | Does not allow |
|---|---|---|
| `models.read` | List models, versions, deployment status/SSE, GPU observation, container info, decommission preview | Mutations (including destructive decommission) |
| `models.plan` | Create deployment / reconciliation plans (C1) | Approve or execute |
| `models.approve` | Approve a plan as a distinct human | Self-approval, deploy |
| `models.deploy` | Activate a selected catalog version (same or newer) | Publish, delete, GPU move, start/stop, rollback to an older version |
| `models.rollback` | Activate an older catalog version (same deploy route) | Publish, delete, GPU move, forward deploy |
| `models.register` | Create or update a registration | Decommission |
| `models.move` | Change GPU placement | Deploy a different digest |
| `models.lifecycle` | Start, stop, restart containers | Delete registration |
| `models.decommission` | Remove a registration | Deploy |
| `models.publish` | Publish a catalog artifact | Site activation |
| `models.revoke` | Mark a catalog artifact revoked | Site activation |
| `models.manage` | **Legacy.** Compatibility alias for the pre-A3 set below | `plan`, `approve`, `publish`, `revoke` |

## Compatibility mode

Existing custom roles that grant `models.manage` keep the pre-A3 actions:

`read`, `register`, `deploy`, `rollback`, `move`, `lifecycle`, `decommission`

They do **not** receive `plan`, `approve`, `publish` or `revoke`. OWNER and
ADMIN continue to hold every permission. Prefer granting fine-grained
permissions for new roles; stop assigning `models.manage` once clients are
updated.

## Trusted identity

- Session callers: tenant and actor come from the verified session. Request
  bodies cannot forge `actorUserId` / `tenantId`.
- Machine callers: short-lived HMAC tokens (`PACS_SITE_MACHINE_TOKEN_KEY`)
  bound to `PACS_SITE_ID`, audience `pacs-ai-model-admin`, scopes, optional
  registration allowlist, and (for agents) `on_behalf_of` a human.
- Site is derived from configuration, never from the caller.
- Approvals deny when the approver subject, on-behalf-of, service id or
  delegation parent matches the requester.
- Queued deployments re-check the recorded actor still holds deploy/move/
  rollback before irreversible execution. Machine and delegated actors
  re-check the persisted scope snapshot (and optional live grant lookup)
  against this host's `PACS_SITE_ID`; human actors re-resolve the user
  assignment. Automatic `system:*` placement actors bind an explicit system
  principal at queue time and skip the user lookup at execution.
- Service boundaries fail closed when no trusted principal is bound.
  Registration-scoped credentials are enforced on container lifecycle, list,
  versions, container info, GPU model rows, and deployment status/SSE.
  Machine tokens authenticate only on model-admin routes (not proxy, feedback,
  quota, or ingestion).

Study-service credentials (`/internal/v1/inference/...`) stay separate.

## Migration notes

1. Inventory custom roles that include `models.manage`.
2. Replace with the minimum fine-grained set for each role.
3. Keep `models.manage` during client rollout; remove after viewers and
   agents request only the new permissions.
4. Provision per-site machine keys and `PACS_SITE_ID` before issuing agent
   tokens. Emergency / break-glass access is deferred (see
   `docs/deployment-audit.md`); routine deploy credentials must not become
   break-glass.

## Emergency access

Routine deploy credentials must not become emergency break-glass. Emergency
access (MFA, expiry, alerting) is deferred under A5 until real MFA and
incident routing exist; see `docs/deployment-audit.md`.

## Create-only registration notes (A2)

- **Abandoned reservations:** if a process crashes after reserving a
  tenant+name identity key and before insert or release, later creates return
  `DUPLICATE_RECORD`. Manual recovery: confirm there is no model document for
  that attempt, then delete the orphaned key document. An automated reaper is
  out of A2 scope.
- **Rolling deploy:** old api-pacs replicas skip the identity-key guard. Staging
  rollouts must be all-at-once or drain old replicas before serving registration
  traffic on the new binary.
- **Legacy tenant scans:** `loadLegacyRegistrationClaims` still reads every
  model for the tenant inside reserve/insert transactions. Acceptable at
  current tenant sizes; replace with a keyed index in a follow-up if needed.
