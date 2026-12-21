# Go Model Manager (Phases 3-5)

This implements the scheduler and inference gateways in initiative #339. A
single host manager is constructed in the api-pacs dependency container and shared
by user and internal inference paths. It is disabled by default, and the
study-service gateway is independently opt-in. **Merging this code does not
enable managed inference on a deployed host.**

## Configuration

| Setting | Default | Meaning |
| --- | --- | --- |
| `MODEL_MANAGER_ENABLED` | `false` | Route api-pacs inference through the shared manager when enabled. |
| `GPU_MEMORY_BUDGET_MIB` | required when enabled | Upper bound for managed GPU use, before subtracting the safety margin. |
| `GPU_MEMORY_SAFETY_MARGIN_MIB` | `1024` | Headroom excluded from scheduling. |
| `GPU_MEMORY_BUDGETS_MIB` | unset | Optional UUID-to-budget JSON object enabling separate GPU ledgers; replaces the scalar budget. |
| `MODEL_IDLE_SWEEP_SECONDS` | `0` | Optional proactive idle offload interval; 0 disables the sweeper. |
| `MODEL_RETAIN_PEAK_WHILE_LOADED` | `true` when enabled | Hold the GPU peak reservation until confirmed unload; set false only after validating post-inference allocator residency. |
| `MODEL_GPU_MEMORY_RESERVATION_PERCENT` | `100` | Conservative scaling of GPU peak declarations, rounded up; integer 100–1000. Does not modify immutable image metadata. |
| `MODEL_QUEUE_TIMEOUT_SECONDS` | `600` | Maximum time waiting for admission, including startup/readiness and eviction. |
| `MODEL_EVICTION_POLICY` | `idle-timeout` | `lru-on-demand` lets a waiting request evict the least recently used idle model. |
| `MODEL_MIN_RESIDENCY_SECONDS` | `30` | Minimum idle time before `lru-on-demand` (or an automatic move) may evict a model. |
| `MODEL_GPU_MEASURE_INTERVAL_SECONDS` | `5` | Period of the per-process GPU memory sampler; `0` disables it. |
| `MODEL_GPU_MEASURE_STATE_PATH` | unset | Store measurements in this JSON file instead of the Postgres table `model_gpu_measurements`. |
| `MODEL_RESERVATION_SOURCE` | `declared` | `measured` reserves from observed peaks once enough predictions were seen. |
| `MODEL_MEASURED_MIN_SAMPLES` | `10` | Observed completed predictions required before a measured reservation applies. |
| `MODEL_MEASURED_MIN_BUSY_SECONDS` | `1` | How far into a prediction a sample must be taken to observe it (two samples also count). |
| `MODEL_MEASURED_SAFETY_PERCENT` | `125` | Scaling of the measured peak (plus 256 MiB); integer 100-1000. |
| `MODEL_GPU_PLACEMENT` | `pinned` | `propose` serves the placement plan; `auto` also applies one move per interval. |
| `MODEL_GPU_PLACEMENT_INTERVAL_SECONDS` | `300` | Period of the automatic placement loop; 30-86400. |
| `MODEL_GPU_PLACEMENT_MIN_IDLE_SECONDS` | `900` | Idle time required before `auto` may redeploy a loaded model. |
| `MODEL_GPU_PLACEMENT_WINDOW` | unset | Daily local-time window for automatic moves, e.g. `22:00-06:00`; empty allows any time. |
| `MODEL_GPU_ALLOWED_UUIDS` | all configured GPUs | Comma-separated GPUs a plan may move models to. |
| `MODEL_GPU_PLACEMENT_TENANT_ID` | required for `auto` | Workspace whose models the automatic loop may move. |
| `MODEL_GPU_PLACEMENT_ACTOR` | `system:gpu-auto-placement` | Actor recorded on automatic deployments. |

Measured reservations and placement are described in
[multi-gpu-model-placement.md](multi-gpu-model-placement.md).

For example, a budget of 81920 MiB with a 4096 MiB margin gives 77824 MiB
schedulable capacity. The operator must also exclude capacity assigned to other
GPU services. No instantaneous free-memory measurement overrides reservations.
Invalid enabled configuration fails startup. Disabling the flag keeps the
api-pacs direct provider path unchanged. Load plus prediction and detached
cleanup each have a five-minute bound (`Config.OperationTimeout`).

## Prediction contract

`Manager.Predict(ctx, fullContainerID, preparedRequest)` accepts a registered,
canonical 64-character Docker container ID. The gateways resolve this ID from
an authorized model registration; they do not accept an arbitrary host.

1. Queue in arrival order for that model. The oldest eligible request gets
   admission; a busy model does not block another model's queue.
2. Inspect/start Docker and wait for model metadata, reusing the ingestion
   readiness helper. Read and validate the runtime and resource contract.
3. Reserve the model's conservative peak before loading or prediction. With the
   safe default, a loaded model retains its entire peak reservation. Admission
   decisions are serialized;
   admitted models can execute concurrently if their combined peaks fit.
4. When capacity is insufficient, unload eligible idle models in LRU order.
   Never evict a model while its load, inference, cleanup or eviction is active.
   Idle eligibility timers wake waiting requests without another incoming request.
5. Retain the conservative GPU peak reservation on success until a confirmed
   process-exit unload. READY does not prove CUDA allocator caches were returned
   to the driver. Update last use and wake waiters. A CPU-only model still gets
   one active request. Explicitly disabling retained peaks restores the older
   resident-to-peak optimization and requires measured evidence that the declared
   resident bound holds after every supported inference.

Queue exhaustion returns `AdmissionTimeout`, wrapping `ErrQueueTimeout`. Its
HTTP mapping is 503 with a one-second Retry-After. Both gateways apply that
mapping. Caller cancellation remains a context error. A model whose peak
exceeds capacity is rejected immediately once its metadata is known.

## Cancellation and unload

An HTTP cancellation does not imply Python stopped computing. Failed loads,
failed predictions, cancellation, timeout and panic therefore perform bounded
cleanup with a context detached from the request. Queue ownership is released
on all paths; panics propagate after cleanup.

The Python unload endpoint acknowledges before terminating its inference process.
The Docker adapter records the supervised `uvicorn main:app` host PID and waits
for a different worker PID plus an UNLOADED runtime before releasing memory.
Pending process identity is retained across failed unload attempts. The container
and Nginx stay running. Multiple API workers are rejected, as required by V1.

If cleanup cannot be confirmed, the model enters ERROR and its reservation stays
visible and unavailable. This deliberate quarantine prevents overbooking an
uncertain GPU process. A subsequent request retries cleanup before admission.
First-touch runtime failures are also accounted conservatively; an unexpectedly
resident model is cleaned up and rejected for that request instead of silently
being adopted without accounting. `Snapshot()` exposes reservations, states,
active ownership, queue depth and last use for tests and future observability.

## Phase 4 gateways

The existing authenticated user prediction route now calls the shared manager
when configured and preserves its quota reserve/refund behavior. The internal
`POST /internal/v1/inference/predict` route accepts prepared prediction payloads
from study-service, authenticates them with `STUDY_SERVICE_CALLBACK_TOKEN`,
resolves the Docker reference to a canonical ID, and verifies that ID against
the requesting tenant's model registry. Queue timeouts return `503` with
`Retry-After` on both HTTP paths.

Cardio-agent enables the gateway independently with
`PACS_AI_INFERENCE_GATEWAY_ENABLED=true`. Its model and GPU-preprocessor calls
then use this same endpoint; leaving the flag false preserves direct container
calls for standalone and rollback operation.

## Startup reconciliation

When the manager is enabled, api-pacs reads the host-wide set of registered
container IDs from Firestore and completes reconciliation before mounting the
production service. Predictions are rejected until this inventory succeeds.

- Stopped containers remain stopped and are recorded as `UNLOADED` with no GPU
  reservation.
- A confirmed idle `READY` runtime is reconstructed with its conservative peak
  reservation by default and its last-use timestamp.
- A running but busy, transitional, or otherwise ambiguous runtime is marked
  `ERROR` and conservatively reserves its declared peak. Its next request must
  confirm an unload before it can be admitted.
- A registration whose Docker container no longer exists is marked `ERROR`
  with no reservation, because it cannot consume GPU memory. Requests for that
  registration fail until the container or registry is repaired, without
  preventing unrelated models from being managed.
- A running container whose metadata cannot be trusted fails startup closed.
- A reconstructed reservation set that exceeds schedulable capacity does not:
  idle loaded models are unloaded, least recently used first, until it fits. A
  model whose unload cannot be confirmed stays reserved in `ERROR`; if a device
  is still over its budget it admits nothing until that quarantine is released.
- Duplicate registrations sharing one canonical container ID are counted once.

Reconciliation never cold-loads a model or starts a stopped container. Only one manager process may own the host GPU budgets. Replicas remain outside
the supported scope. Explicit multi-GPU placement and per-device budgets are
now available; see [per-GPU placement and idle offloading](multi-gpu-model-placement.md).

## Model power: wake and auto-sleep

A registered model is in one `ModelPower` state (`entity.ModelPower`, which
also holds the only transition table):

| State | Meaning | Leaves it |
| --- | --- | --- |
| `sleeping` | Container stopped | Wake from the viewer |
| `waking` | Started, does not answer yet; its GPU memory is reserved | Answers: `running`. Exits, or `PACS_AI_MODEL_WAKE_TIMEOUT_SECONDS` (600) passes: `unavailable` |
| `running` | Container runs | Idle for `PACS_AI_MODEL_WAKE_IDLE_MINUTES` (60): `idle_stopping` |
| `idle_stopping` | Being stopped | Stopped: `sleeping`. Stop failed, or in use after all: `running`, retried |
| `unavailable` | Wake failed, or container paused or dead | After a failed wake, the next sweep stops the container: `sleeping` |

An administrator's Start, Stop, Restart or Remove ends the wake session in any
state (`waking`, `running`, `idle_stopping` and `unavailable` can all go to
`sleeping`).

`ModelWakeService.move` is the only writer of a state. Sessions are rows of
`model_power_sessions` (migration 000028, required before a wake works) and are
restored at start-up. Each transition is logged as
`[model-power] transition ... from= to= reason= count=`.

### Which containers auto-sleep may stop

Only a container with a stored session, and only while it still runs on the
start that session recorded (`started_at`, Docker's start time). A wake records a
start only when it is provably its own: the container was stopped immediately
before, Docker answered that this call started it (204, not 304), and the start
time lies within the call. The proof compares Docker's clock with that of
api-pacs, so both must run on the same host.

Every other running container is always on and is never stopped: one started by an
administrator, by a dispatch, with the docker CLI, by Docker's restart policy or
after a host restart, and one whose wake api-pacs did not survive long enough to
record. A woken model that crashed and was restarted by Docker therefore stays on
until somebody stops it or puts it under auto-sleep again.

An administrator's Start, Stop, Restart or Remove and the wake service never act
on a container at the same time. The action waits up to 30 s for a start or stop
of the wake service that is with Docker, then answers 409 `MODEL_GOING_TO_SLEEP`
and changes nothing. Start of a container that already runs gives it no new start
time, so it answers 503 `INFERENCE_UPGRADE_UNAVAILABLE` when the end of the wake
session cannot be stored.

### When a model counts as in use

An idle model is stopped only when none of these is true, checked before the
decision and once more in `idle_stopping`, where new predictions are refused:

- a prediction, report rendering, input preview, viewer run request or dispatch
  through api-pacs is running;
- an execution is `pending`, `queued` or `running` in
  `ingestion_processing_jobs`, was updated in the last 24 hours, and its ingestion
  job names the container or a registration of it, in any tenant;
- the model's runtime reports a request, a load or an eviction in progress, or a
  request less than the idle time ago (this covers callers that go to the model
  directly);
- a model deployment runs;
- one of these answers is missing. The model is then kept and the reason logged
  (`[model-power] ... kept`). A model without the runtime endpoint (404) is
  judged by the other checks.

A new viewer run is refused (503 `INFERENCE_MODEL_UNAVAILABLE`) while its model is
`idle_stopping` or `unavailable`. An automatic or manual run that is accepted
during a stop waits for its end and then starts the container again, which makes
the model always on.

An open result page of a web-app model is not a use.

### Models woken before migration 000028

They have no session, and nothing in Docker tells them from always-on models, so
none is adopted automatically. After the upgrade an administrator (permission
`models.manage`) does one of these once per such model:

- `POST /v1/inference/model/{registration id}/auto-sleep` puts the running
  container under auto-sleep; its idle time starts at that moment. The call is
  idempotent, and Start makes the model always on again;
- or stop it.

### Cost

A tick every 5 s reads memory only unless a model is waking (then one inspection
and up to two model calls per waking model). A sweep every minute writes the last
use of models used since the previous one. Each running woken model is inspected
every 10 minutes. The run query (partial index
`idx_ingestion_processing_jobs_active_model`), one read of the model
registrations and the runtime call are made only
for a model past its idle time: twice when it is stopped, once per minute while
something still uses it.

## Reservations of containers replaced outside the gateway

A model container can be replaced without the gateway, for example by a rollout
script that stops and renames the old container and starts a new one under the
same name. The manager would keep the old container's reservation until the next
restart, and every attempt to release it would address the new container, which
answers to the old name.

Every 30 seconds, at each idle sweep, and before a request that is short of
memory waits or evicts a neighbour (at most once every 5 seconds), the manager
inspects the container of every reservation it holds:

- a container that no longer exists, or exists but is stopped, has no process
  and no GPU memory: its reservation is dropped
  (`[model-manager] ghost reservation dropped ... reason=container_missing|container_stopped`);
- if another container now holds exactly the name the manager knew, is not in
  the inventory yet and is idle, it is adopted with the reservation its state
  calls for: nothing when unloaded, the resident reservation when loaded
  (`[model-manager] replacement adopted ...`). A replacement that is serving a
  request is not adopted; it is accounted for at its first managed request;
- a container that was renamed but still runs keeps its reservation and is
  addressed by its new name;
- when Docker does not answer, nothing changes.

Reservations owned by an admitted request, a queue, a drain or a deployment are
never examined. Events are counted in `model_manager_events_total` as
`ghost_reservation` with outcome `dropped` or `adopted`. The registration must
still be pointed at the new container ID by whoever replaced it: the manager
only receives requests for registered container IDs.

## Operational metrics

Aggregate Model Manager metrics are exposed through the existing authenticated
`/debug/vars` surface. They use bounded labels and never include tenant,
patient, study, request, container, or arbitrary model identifiers.

| Metric | Meaning |
| --- | --- |
| `model_manager_ready` | `1` only after successful startup reconciliation. |
| `model_manager_models` | Current model count by bounded runtime state. |
| `model_manager_loaded_models` | Count of runtimes known or conservatively assumed loaded. |
| `model_manager_gpu_memory_mib` | Capacity, resident, active, reserved, and available reservations. |
| `model_manager_queue_depth` | Total requests currently waiting for admission. |
| `model_manager_reconciliations_total` | Startup/retry reconciliation outcomes. |
| `model_manager_events_total` | Eviction, recovery, and admission-failure outcomes. |
| `model_manager_duration_seconds_count` | Queue, cold-start, warm/cold inference, eviction, execution, and reconciliation observations. |
| `model_manager_duration_milliseconds_sum` | Duration sum for the same bounded operation/outcome labels. |
| `model_manager_duration_seconds_bucket` | Bounded duration histogram buckets. |

The memory gauges are declared reservations, not instantaneous NVML readings.
`resident + active = reserved`, and `available = capacity - reserved`.

## Rollout boundary

Merging Phase 5 still does not enable managed inference. Deploy api-pacs and the
study-service workers with both routing flags disabled, verify health and model
metadata, then enable `MODEL_MANAGER_ENABLED` first. Startup must report a
successful inventory and the debug gauges must match the declared working set.
Only then enable `PACS_AI_INFERENCE_GATEWAY_ENABLED` for study-service and run
representative XA, US, and CT cold/warm/eviction tests. Roll back by disabling
the study-service gateway first and the manager second, then restoring the
pre-rollout images if necessary.

## Validation

The Go tests run with `-race` in the model-runtime workflow. They cover per-model
FIFO, concurrent distinct models, resident/peak accounting, safety margin, LRU and
idle timers, queue/operation timeouts, cancellation, partial load failure, panic,
cleanup quarantine and retry, CPU models, malformed lifecycle responses, stopped
container startup races, and unload acknowledgement before actual process exit.
The implementation is tested with fake Docker state and local HTTP lifecycle
servers. Production routing remains unchanged until its flags are enabled.

## Live GPU acceptance (2026-10-03)

Validated the Go manager on an A100 80 GB host against temporary CathEF,
EchoPrime, and TotalSegmentator containers using existing local DICOM fixtures.
The test used the actual model memory declarations, a 5154 MiB schedulable budget,
and a one-second idle eligibility timeout in the temporary containers only.

All acceptance checks passed:

- Start a stopped container and complete a cold prediction.
- Queue real CathEF predictions with maximum active concurrency of one, and cancel
  a queued request without sending it to the model.
- Complete angiography, echo and CT predictions through the manager.
- Evict idle models to admit another peak reservation; confirm LRU order across
  two resident models and confirm that Docker containers stay running.
- Cancel an EchoPrime request after its HTTP body is sent. Retain its full 5154 MiB
  reservation while remote work is uncertain, then confirm process cleanup and
  successfully run the next prediction.
- Unload all test models and remove all three temporary containers.

The run exposed an opaque cancellation error from the legacy prediction client;
the manager now preserves the operation context cause alongside provider errors,
with a dedicated regression test. Host GPU use returned from a 4413 MiB observed
peak to its 4 MiB baseline. Production container IDs and start times were unchanged.
This is isolated acceptance evidence; it does not activate production gateways or
replace the host-wide startup reconciliation still required for rollout.

## GPU overfill incident and deployment audit (2026-11-12)

A deployed host ran the new backend image with admission and background gateway
flags absent. Manual and automatic callers therefore loaded models directly.
CUDA out-of-memory errors followed while system RAM remained abundant. Unloading
idle models gave temporary relief but did not prevent background calls from
loading them again. Enabling only the API manager is insufficient: enable the
managed gateway on study-service and every Celery worker as well.

JEPA also demonstrated retained CUDA allocation exceeding its published resident
and peak declarations after failed inference. Default peak retention prevents
reusing the resident-to-peak difference while its process still owns allocator
caches. `MODEL_GPU_MEMORY_RESERVATION_PERCENT=150` provides conservative peak
headroom for this host until model memory declarations are remeasured and
released. A 24576 MiB budget with a 4096 MiB safety margin gives 20480 MiB
schedulable capacity; JEPA's 11000 MiB declaration reserves 16500 MiB under this
policy. Underestimates larger than the configured headroom can still cause OOM;
observe actual maximum GPU use across supported inputs and failures. This is a
reservation policy, not an instantaneous NVML allocator or a memory guarantee.

Run the read-only routing check after deployment:

```sh
python scripts/check-gpu-admission.py
```

It fails if the API manager, peak retention or idle sweeper is disabled, or if
any running study-service/Celery caller lacks managed routing. It prints no
secrets. A pass checks configuration only: separately confirm startup
reconciliation, accurate image memory contracts, isolated GPU placement or
conservative scalar capacity, and confirmed offload/reload in runtime metrics.

Drain automatic workers and active manual requests before changing ownership of
the GPU ledger. Unload idle resident models and wait for their inference process
exit before starting the manager with conservative reservations. Recreate every
caller to apply gateway environment changes. Preserve model registration and
processing history throughout; deleting registrations is not a memory fix.
