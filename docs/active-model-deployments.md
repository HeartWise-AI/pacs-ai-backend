# Active model deployments (PACS-453 / CA-276)

PACS-AI is the authority for the artifact currently registered for each tenant.
DockerHub tags and study-service code pins are not deployment evidence.

To carry out a deployment, follow [Deploying a model on a site](deploying-on-a-site.md).

`GET /internal/v1/inference/deployments` requires the existing trusted
`STUDY_SERVICE_CALLBACK_TOKEN`. Its version-1 snapshot contains `revision` and
`models`; each entry carries `tenantId`, `registrationId`, `modelName`,
`modelVersion`, `catalogVersionId`, `imageDigest`, `containerId`, `localImageId`
and `state`. The internal service token can read all tenants so a shared
study-service process can converge; public model endpoints retain tenant checks.
Study-service filters its public discovery by authenticated tenant.

The registry reads current Firestore registrations, not deployment history, and
checks their container/image identities against Docker. Modern registrations use
the verified deployment snapshot, including the canonical artifact model name
for newly validated deployments. Older snapshots and legacy registrations recover
the canonical name from model release labels or the runtime's model-info contract;
an editable registration display name is never used as the adapter identity.
Unverifiable registrations become `UNAVAILABLE`, not an invented/default version.
`READY` means the deployment identity is resolvable; it does not promise that a
GPU is admitted or that a cold container is already running. Legacy cold images
without trustworthy labels need their existing readiness path before runtime
metadata can be verified. Registry reads never start inference containers.

The revision is a content hash, not a monotonic version: rollback can restore a
previous hash. On startup and every 30 seconds, PACS-AI reconciles the registry and
POSTs `/ingest/deployments/refresh` using `STUDY_SERVICE_BASE_URL` and
`STUDY_SERVICE_INGEST_TOKEN`. Only a successful acknowledgement advances the last
notified revision. Study-service independently refreshes on startup/periodically,
so either startup order and lost notifications recover without manual intervention.

## Confirming deployment before resuming ingestion

For upgrades and GPU moves with linked ingestion jobs, the API keeps jobs paused
while study-service pulls the new registration. The refresh response must be HTTP
200 with a JSON `revision` matching a fresh API registry read. The same snapshot
must contain the exact `READY` identity for that tenant and registration, including
the new container, model name and version, catalog version, digest and local image.
The HTTP request has a 15-second timeout within a 30-second confirmation deadline.

Only running jobs need this confirmation. When every linked job was stopped, nothing
resumes, and the jobs are re-pointed without asking study-service. When one was
running, the API asks study-service for a refresh before it pauses the jobs, and again
before it drains the live model. A study-service with managed discovery disabled
answers 409: it routes by its static configuration and would refuse the new version.
The deployment then fails at `drain_active` with the model and the jobs as they were.
On such an installation, stop the linked jobs, deploy, update the study-service
configuration, then start the jobs.

Stale or unavailable discovery after the switch triggers activation rollback. Jobs
return to their original routing and run states after the previous registration is
restored, with the snapshot it had, complete or not. If that restoration fails, jobs
stay paused and the operation reports rollback failure. The API log names the failed
step (`event=rollback_step_failed`).

## How a rollback ends

A rollback first restores the registration, when the switch had replaced it. If that
fails, nothing else is changed: the registration names the candidate, the candidate
keeps answering direct requests, the jobs stay paused, and the next deployment of the
model starts from the candidate.

Then the model manager ends the rollback in one step (`RestorePredecessor`). It gives
the candidate up: admission to it is closed for good, the request it admitted is
awaited, and the model is unloaded. While it waits it holds the candidate's drain
gate, so no other request or sweep unloads the candidate in between. It then reopens
the previous container. The previous container is not loaded again by the rollback:
the first request loads it, after unloading whatever an uncertain step left behind.
No failed unload or load can keep the previous container closed.

The linked jobs are then given back with the routing they had, and the pause record
is consumed. A job that was stopped is stopped again in every case. A job that was
running starts again only when the previous container admits requests.

| What happened | Previous container | Candidate | Linked jobs | Operation |
| --- | --- | --- | --- | --- |
| Candidate unloaded | admits requests | closed, no memory, container removed | given back with their original status | `ROLLED_BACK` |
| Candidate could not be unloaded | admits requests | closed; its reservation is taken by the next request that needs the memory (retried every minute), by the idle sweep, or dropped once the container is gone; container kept | given back with their original status | `FAILED`, rollback error |
| Candidate still busy after `RollbackTimeout` | closed until the candidate is idle, then reopened by the manager without a restart | closed; its memory can be taken as soon as it is idle; container kept | stopped jobs are stopped again, running jobs stay `PAUSED_FOR_DEPLOY` | `FAILED`, rollback error |

The third case is logged as `event=rollback_step_failed step=restore_predecessor`
and `event=ingestion_jobs_left_paused jobs=N`, and by the manager as
`rollback: candidate=… is still busy` and later `predecessor=… admits requests again`.
A request is bounded by the manager's queue and operation timeouts, so the wait ends.
A candidate whose process never answers is ended by stopping its container. Until the
candidate is idle, the previous container cannot be drained, replaced or loaded by
another deployment or by a manual stop or restart.

A job left paused is resumed by an administrator (Start or Stop on the job, logged
as `event=abandoned_pause_released`) or by the next deployment of the model that
succeeds, which re-points it and gives it the status it had before the first pause.
A deployment that fails gives such a job back as it found it, still paused: it does
not start a job that an earlier rollback had to leave paused.

A deployment also deletes the pause records earlier deployments of the same
registration left in `model_deployment_ingestion_pauses`
(`event=superseded_ingestion_pauses_dropped`). Such a record remains when the
registration could not be restored or the jobs could not be given back, and
would otherwise keep an old container from being retired.
Installations without study-service should leave both `STUDY_SERVICE_BASE_URL`
and `STUDY_SERVICE_INGEST_TOKEN` empty. Setting only one fails confirmation.
Deployments with no linked jobs continue to use periodic discovery.

New dispatches include `deployment`. Study-service persists that identity with
the job and returns it in `X-PACS-Deployment` on predictions. Both buffered and
streaming handlers validate tenant, registration and exact active identity before
admission and route by immutable container ID. A queued request cannot silently
target a replacement image. Old clients without this header retain their existing
gateway behavior for rollout compatibility. Existing ingestion jobs deliberately
pinned to an old version still require an explicit update/new execution; this
does not rewrite ingestion configuration or historical results.

## Interrupted deployment recovery

Apply PostgreSQL migration `000022` before upgrading the API. Each deployment
with linked jobs writes its pause record and stops the jobs in one transaction.
The record contains the target identity and each job's original routing and status.
If the record cannot be written, the pause fails. Activation and rollback consume
the record in the same transaction as the corresponding job changes.

After a restart, the API keeps the deployment lock while checking the registration,
Docker identity and configured study-service discovery. For an unchanged source
it restores the original routing. For a verified target it finishes propagation.
Only jobs that were running resume. Recovery leaves processing history intact
and never replays Docker operations. The operation remains `INTERRUPTED` even
when the jobs were recovered.

If any job has changed since the pause or the active deployment cannot be verified,
the operation requests operator review. Compare the registration and container
with the snapshot in `model_deployment_ingestion_pauses` for the operation ID.
Check the current jobs and outstanding processing before manually resolving
the affected set. Retain unresolved records until that review is complete: the
next deployment of the same registration deletes them.
Do not roll back the migration with outstanding pauses. Operations interrupted
before this migration have no saved job state to recover.

## Retiring stopped predecessors

Cleanup defaults to off. Apply PostgreSQL migration `000023` before setting
`MODEL_PREDECESSOR_CLEANUP_ENABLED=true`. The retention period defaults to
30 days. Set `MODEL_PREDECESSOR_RETENTION_DAYS` to an integer from 1 to 3650.
An invalid value disables cleanup.

Only version upgrades performed with cleanup enabled can add a record. After
the switch the API records the full ID, image and exact Docker exit timestamp
of a predecessor it stopped. It does not enroll historical containers,
already-stopped containers or GPU moves.

On startup and hourly, the API protects the newest recorded rollback container
for each tenant and registration, regardless of age. Older records require a
verified rollback container and a matching live successor. The API checks
registrations across tenants, ingestion jobs, outstanding pause records and
active operations. It skips changed containers and retries failures on the
next pass. Docker removal uses the full ID without force or volume removal.
The API never prunes images, networks or other Docker objects.

## Pinned metadata

`GET /internal/v1/inference/metadata` requires the same trusted gateway token,
`X-Tenant-ID` and a complete `X-PACS-Deployment` JSON identity. It returns
`deployment`, `modelInfo` and `modelFacts`; the latter two retain the model's
original JSON envelopes, selector fields and languages. No client-supplied URL
or mutable container alias is accepted.

The service validates the tenant/registration and immutable image/container
identity, verifies Docker's generated 12-character container-ID hostname, reads
model-info, model-facts and model-info again, then revalidates the deployment
and image identity. Container renames cannot retarget the metadata requests.
A stale pin or mid-read upgrade fails closed (409); a removed
or foreign registration is rejected (404). Missing/invalid identity is 400.
Unreachable or invalid runtime metadata is an error, not empty usable metadata.
The transport permits only the two metadata endpoints, rejects redirects and
environment proxies, and bounds each envelope to 4 MiB. Legacy model-info
validation uses the same bounded transport. Resource/provenance contracts are
validated before metadata is returned. Reads do not load weights or run inference.

Study-service uses this endpoint both for pinned execution facts and managed
model details. Static DNS URLs remain for standalone execution only. Roll out
this endpoint before the companion study-service API/all-worker image; no new
migration or inference image is needed. Roll back study-service before removing
the endpoint. Metadata failures do not authorize retries or historical replay.

Deploy this backend before enabling the companion study-service change. API and
workers must share the new study-service image and its additive deployment-column
migration; drain or explicitly redispatch legacy unpinned queued jobs. Adapters,
modality safeguards, queues and concurrency remain study-service configuration,
not dynamically executable code from the registry. No model images or frontend
changes are needed. This feature does not itself authorize a production rollout.

## Synthetic validation

The Go suites cover legacy metadata, unavailable identities, stable revisions,
notification retry, authorization, cross-tenant rejection and deployment drift.
For the companion HTTP test, run from `api-pacs`:

```sh
DEPLOYMENT_REGISTRY_FIXTURE_ADDR=127.0.0.1:18763 \
  go test ./module/inference/interfaces/http/rest \
  -run '^TestDeploymentRegistryFixtureServer$' -v -count=1 -timeout=12m
```

Then run cardio-agent's `study-service/tests/integration/test_pacs_deployment_registry.py`
with `PACS_REGISTRY_FIXTURE_URL=http://127.0.0.1:18763`. This uses real Go handlers
and a fake Docker provider with synthetic versions, never installed inference
containers. The Python test restores version 9.0.0; shut down via
`POST /fixture/shutdown`. If containerizing the fixture, publish only to loopback
and use `--rm`. The fixture also expires automatically after ten minutes.
