package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"

	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// ModelWakeService starts the stopped container of a registered model on
// request from the viewer ("sleeping" model) and stops it again after an idle
// period. It only ever starts containers that are already registered for the
// tenant; it never creates, recreates or moves containers.
type ModelWakeService struct {
	Models interface {
		SelectInferenceModelByID(ctx context.Context, ID string) (entity.InferenceModel, error)
	}
	Docker interface {
		GetContainerInfo(ctx context.Context, containerID string) (dockerTypes.GetContainerInfoResult, error)
		// StartStoppedContainer reports whether this call started the container;
		// false when it already ran.
		StartStoppedContainer(ctx context.Context, containerID string) (started bool, err error)
		StopContainer(ctx context.Context, containerID string) error
	}
	GPUs interface {
		Snapshot(ctx context.Context, tenantID string) (GPUAdministrationSnapshot, error)
	}
	// RefuseLifecycle refuses a start while a model deployment runs.
	RefuseLifecycle func(ctx context.Context) error
	// Store keeps the wake sessions across restarts. Nil keeps them in memory
	// only (tests).
	Store ModelPowerStore
	// Ready reports whether the model in a running container answers and is not
	// loading. Nil takes a running container as ready.
	Ready func(ctx context.Context, containerName string) bool
	// Runs reports whether an execution of the model is waiting or running, and
	// Activity what the model says about its own use. Both are asked before a
	// container is stopped; an error means "unknown" and nothing is stopped.
	// Nil skips them (tests).
	Runs     func(ctx context.Context, session entity.ModelPowerSession) (bool, error)
	Activity func(ctx context.Context, containerName string) (ModelActivity, error)

	// DefaultGPUMiB is the GPU memory a model needs when nothing better is
	// known; PerModelGPUMiB overrides it by registration name or model-info id.
	DefaultGPUMiB  int
	PerModelGPUMiB map[string]int
	// MarginMiB is kept free on every GPU the model can use.
	MarginMiB int
	// IdleTimeout stops a woken model this long after its last prediction.
	// Zero disables auto-sleep.
	IdleTimeout time.Duration
	// WakeTimeout is how long a model may take to answer after its start;
	// then it is unavailable and its container is stopped. Zero means 10 min.
	WakeTimeout time.Duration
	// RateWindow is the minimum time between two wake requests of one user
	// for one model.
	RateWindow time.Duration
	Now        func() time.Time

	// admission serializes wakes from the free-memory reading to the stored
	// reservation, so two wakes never count on the same memory.
	admission sync.Mutex
	restoreMu sync.Mutex
	restored  bool

	mu       sync.Mutex
	sessions map[string]*wakeSession
	// uses counts the running uses per container ID, with or without a session.
	uses map[string]*modelUse
	// sessionsKnown: restore has filled sessions (guarded by mu).
	sessionsKnown bool
	// operators holds the administrators' actions per container ID.
	operators   map[string]*operatorActions
	lastWake    map[string]time.Time
	transitions map[string]int
	lastSweep   time.Time
}

// wakeSession is a stored session plus what only this process knows. Its
// fields are guarded by ModelWakeService.mu.
type wakeSession struct {
	entity.ModelPowerSession
	// starting: this process is between the claim of a wake and the inspection
	// after Docker's start call. Administrators' actions wait for its end.
	starting bool
	// startedFrom and startedTo enclose the start call that Docker confirmed as
	// ours; startedBefore is the container's start before it.
	startedFrom, startedTo, startedBefore time.Time
	// ended: the session is over; nothing may move it again.
	ended bool
	// moving: a transition is being stored.
	moving bool
	// touched: LastUsedAt is newer than the stored one.
	touched bool
	// stopping: this process is inside the final checks and Docker's stop call.
	stopping bool
	// heldMiB is the reservation of a wake that ended at heldSince. It counts
	// until the GPU is sampled again.
	heldMiB   int
	heldSince time.Time
	// checkedAt is the last inspection of a running model's container.
	checkedAt time.Time
}

// modelUse is the running uses of one container.
type modelUse struct {
	active int
	last   time.Time
}

// operatorActions is what administrators do to one container.
type operatorActions struct {
	active int // in progress now
	begun  int // ever
}

// WakeRequest identifies the model to wake. ModelGPUMiB is the memory the
// model declares (model-info resources), zero when it declares none.
type WakeRequest struct {
	TenantID       string
	UserID         string
	RegistrationID string
	ModelID        string
	// ModelName is the model-info name: a retired model is not woken.
	ModelName   string
	ModelGPUMiB int
}

// WakeResult reports the container state after the request.
type WakeResult struct {
	State       string `json:"state"`
	ContainerID string `json:"containerId"`
	RequiredMiB int    `json:"requiredMiB,omitempty"`
}

// WakeCapacityError explains a refused wake: no GPU the container can use has
// enough free memory.
type WakeCapacityError struct {
	RequiredMiB  int
	AvailableMiB int
}

func (err *WakeCapacityError) Error() string { return apiError.ModelWakeNoGPUCapacity }

// NewModelWakeServiceFromEnv reads the wake and auto-sleep settings:
// PACS_AI_MODEL_WAKE_DEFAULT_GPU_MIB (10240), PACS_AI_MODEL_WAKE_GPU_MARGIN_MIB
// (1024), PACS_AI_MODEL_WAKE_GPU_MIB (JSON {"med-gemma": 10240}),
// PACS_AI_MODEL_WAKE_IDLE_MINUTES (60; 0 disables auto-sleep),
// PACS_AI_MODEL_WAKE_TIMEOUT_SECONDS (600) and PACS_AI_MODEL_WAKE_RATE_SECONDS
// (30).
func NewModelWakeServiceFromEnv() *ModelWakeService {
	service := &ModelWakeService{
		DefaultGPUMiB: envInt("PACS_AI_MODEL_WAKE_DEFAULT_GPU_MIB", 10240),
		MarginMiB:     envInt("PACS_AI_MODEL_WAKE_GPU_MARGIN_MIB", 1024),
		IdleTimeout:   time.Duration(envInt("PACS_AI_MODEL_WAKE_IDLE_MINUTES", 60)) * time.Minute,
		WakeTimeout:   time.Duration(envInt("PACS_AI_MODEL_WAKE_TIMEOUT_SECONDS", 600)) * time.Second,
		RateWindow:    time.Duration(envInt("PACS_AI_MODEL_WAKE_RATE_SECONDS", 30)) * time.Second,
	}
	if raw := strings.TrimSpace(os.Getenv("PACS_AI_MODEL_WAKE_GPU_MIB")); raw != "" {
		perModel := map[string]int{}
		if err := json.Unmarshal([]byte(raw), &perModel); err != nil {
			log.Printf("[model-wake] PACS_AI_MODEL_WAKE_GPU_MIB is not a JSON object of MiB: %v", err)
		} else {
			service.PerModelGPUMiB = perModel
		}
	}
	return service
}

func envInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		log.Printf("[model-wake] %s=%q is not a non-negative integer; using %d", name, raw, fallback)
		return fallback
	}
	return value
}

func (service *ModelWakeService) now() time.Time {
	if service.Now != nil {
		return service.Now()
	}
	return time.Now()
}

// requiredMiB is the GPU memory the model needs: an explicit per-model
// setting, else its declared peak, else the default.
func (service *ModelWakeService) requiredMiB(model entity.InferenceModel, request WakeRequest) int {
	for _, key := range []string{model.Name, request.ModelID, model.ID} {
		if value, ok := service.PerModelGPUMiB[key]; ok && value > 0 {
			return value
		}
	}
	if request.ModelGPUMiB > 0 {
		return request.ModelGPUMiB
	}
	if service.DefaultGPUMiB > 0 {
		return service.DefaultGPUMiB
	}
	return 10240
}

// Wake starts a registered model's stopped container when every GPU it can use
// has room for it. It is idempotent: a running container is reported as such,
// and a wake in progress is returned instead of starting a second one.
func (service *ModelWakeService) Wake(ctx context.Context, request WakeRequest) (WakeResult, error) {
	if strings.TrimSpace(request.TenantID) == "" || strings.TrimSpace(request.RegistrationID) == "" {
		return WakeResult{}, errors.New(apiError.InvalidPayload)
	}
	if retired := RetiredModel(request.ModelName); retired != nil {
		return WakeResult{}, retired
	}
	if service.Models == nil || service.Docker == nil {
		return WakeResult{}, errors.New(apiError.InferenceUpgradeUnavailable)
	}
	model, err := service.Models.SelectInferenceModelByID(ctx, request.RegistrationID)
	if err != nil {
		return WakeResult{}, err
	}
	if model.TenantID != request.TenantID || strings.TrimSpace(model.ContainerID) == "" {
		return WakeResult{}, errors.New(apiError.MissingRecord)
	}
	if err := service.restore(ctx); err != nil {
		log.Printf("[model-wake] refused model=%s: wake sessions unreadable: %v", model.Name, err)
		return WakeResult{}, errors.New(apiError.InferenceUpgradeUnavailable)
	}
	if result, waking := service.wakeInProgress(model.ContainerID); waking {
		return result, nil
	}

	session, result, err := service.admitWake(ctx, model, request)
	if err != nil || session == nil {
		return result, err
	}

	// The session is stored: from here on the start is not tied to the request.
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	ours, startErr := service.startOwn(startCtx, session)
	service.mu.Lock()
	session.starting = false
	service.mu.Unlock()
	if startErr != nil {
		log.Printf("[model-wake] start of %s failed: %v", session.ModelName, startErr)
		service.move(ctx, session, entity.ModelPowerUnavailable, "start failed", nil)
		return WakeResult{}, errors.New(apiError.DockerError)
	}
	if !ours {
		service.move(ctx, session, entity.ModelPowerSleeping, "container started by somebody else, always on", nil)
		return WakeResult{State: ModelStateRunning, ContainerID: model.ContainerID}, nil
	}
	service.storeLastUses(startCtx) // the start, so that a restart of api-pacs keeps the session
	return result, nil
}

// startOwn starts the container of a claimed wake and reports whether the start
// is ours. It is when the container was stopped immediately before, Docker says
// this call started it, and its start time lies within the call. Anything else
// is somebody else's start, which auto-sleep must never stop. Administrators'
// actions are excluded meanwhile (session.starting); the docker CLI and
// dispatches are not, hence the proof.
func (service *ModelWakeService) startOwn(ctx context.Context, session *wakeSession) (bool, error) {
	before, err := service.getContainer(ctx, session.ContainerID)
	if err != nil {
		return false, err
	}
	if before.Lifecycle != dockerTypes.LifecycleStopped {
		return false, nil
	}
	from := service.now()
	started, err := service.Docker.StartStoppedContainer(ctx, session.ContainerID)
	to := service.now()
	if err != nil || !started {
		return false, err
	}
	service.mu.Lock()
	session.startedFrom, session.startedTo, session.startedBefore = from, to, before.StartedAt
	service.mu.Unlock()
	after, err := service.getContainer(ctx, session.ContainerID)
	if err != nil || after.Lifecycle == dockerTypes.LifecycleStopped {
		return true, nil // the loop looks again
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if !session.covers(after) {
		return false, nil
	}
	session.recordStart(after)
	return true, nil
}

func (service *ModelWakeService) wakeInProgress(containerID string) (WakeResult, bool) {
	service.mu.Lock()
	defer service.mu.Unlock()
	session := service.sessions[containerID]
	// A claim that is still being stored may fail: the admission lock waits for it.
	if session == nil || session.State != entity.ModelPowerWaking || session.moving {
		return WakeResult{}, false
	}
	return WakeResult{State: ModelStateWaking, ContainerID: containerID, RequiredMiB: session.ReservedMiB}, true
}

// admitWake decides on a wake and stores its session with the GPU
// reservation. A nil session without an error means there is nothing to start.
func (service *ModelWakeService) admitWake(ctx context.Context, model entity.InferenceModel, request WakeRequest) (*wakeSession, WakeResult, error) {
	service.admission.Lock()
	defer service.admission.Unlock()
	service.settle(ctx, model.ContainerID)
	if result, waking := service.wakeInProgress(model.ContainerID); waking {
		return nil, result, nil
	}
	info, err := service.getContainer(ctx, model.ContainerID)
	if err != nil || info.ID != model.ContainerID {
		return nil, WakeResult{}, errors.New(apiError.DockerError)
	}
	service.mu.Lock()
	old := service.sessions[model.ContainerID]
	stopping := old != nil && old.stopping
	over := old != nil && !stopping && !old.starting && (info.Lifecycle == dockerTypes.LifecycleStopped || !old.covers(info))
	service.mu.Unlock()
	if stopping {
		return nil, WakeResult{}, errors.New(apiError.ModelGoingToSleep)
	}
	if over && !service.move(ctx, old, entity.ModelPowerSleeping, "container stopped or started by somebody else", nil) {
		return nil, WakeResult{}, errors.New(apiError.InferenceUpgradeUnavailable)
	}
	switch service.PowerOf(info.ID, info.Lifecycle) {
	case entity.ModelPowerRunning:
		return nil, WakeResult{State: ModelStateRunning, ContainerID: info.ID}, nil
	case entity.ModelPowerWaking:
		return nil, WakeResult{State: ModelStateWaking, ContainerID: info.ID}, nil
	case entity.ModelPowerIdleStopping:
		return nil, WakeResult{}, errors.New(apiError.ModelGoingToSleep)
	case entity.ModelPowerSleeping:
	default:
		// Paused, degraded or unknown: an administrator's case.
		return nil, WakeResult{}, errors.New(apiError.InferenceModelUnavailable)
	}

	rateKey := request.UserID + "|" + model.ID
	service.mu.Lock()
	if service.lastWake == nil {
		service.lastWake = map[string]time.Time{}
	}
	if last, ok := service.lastWake[rateKey]; ok && service.RateWindow > 0 && service.now().Sub(last) < service.RateWindow {
		service.mu.Unlock()
		return nil, WakeResult{}, errors.New(apiError.ModelWakeRateLimited)
	}
	service.lastWake[rateKey] = service.now()
	if len(service.lastWake) > 4096 {
		service.lastWake = map[string]time.Time{rateKey: service.now()}
	}
	service.mu.Unlock()

	if service.RefuseLifecycle != nil {
		if err := service.RefuseLifecycle(ctx); err != nil {
			return nil, WakeResult{}, err
		}
	}

	required := service.requiredMiB(model, request)
	available, err := service.availableMiB(ctx, request.TenantID, info.GPUUUID)
	if err != nil {
		return nil, WakeResult{}, err
	}
	if available < required+service.MarginMiB {
		log.Printf("[model-wake] refused tenant=%s user=%s model=%s container=%.12s required_mib=%d available_mib=%d margin_mib=%d",
			request.TenantID, request.UserID, model.Name, model.ContainerID, required, available, service.MarginMiB)
		return nil, WakeResult{}, &WakeCapacityError{RequiredMiB: required, AvailableMiB: available}
	}

	now := service.now()
	session := &wakeSession{starting: true, ModelPowerSession: entity.ModelPowerSession{
		ContainerID: model.ContainerID, TenantID: request.TenantID, RegistrationID: model.ID,
		ModelName: strings.TrimPrefix(info.Name, "/"), GPUUUID: info.GPUUUID, ReservedMiB: required,
		State: entity.ModelPowerSleeping, StateSince: now, WokenBy: request.UserID, WokenAt: now, LastUsedAt: now,
	}}
	noOperator := func() bool { return !service.operatorActiveLocked(model.ContainerID) }
	if !service.move(ctx, session, entity.ModelPowerWaking, "wake", noOperator) {
		// Another api-pacs process woke it first, an administrator is acting on
		// the container, or the store does not answer: a container without a
		// stored session would never sleep again.
		if result, waking := service.wakeInProgress(model.ContainerID); waking {
			return nil, result, nil
		}
		return nil, WakeResult{}, errors.New(apiError.InferenceUpgradeUnavailable)
	}
	log.Printf("[model-wake] starting tenant=%s user=%s model=%s container=%.12s required_mib=%d available_mib=%d idle_stop=%s",
		request.TenantID, request.UserID, model.Name, model.ContainerID, required, available, service.IdleTimeout)
	return session, WakeResult{State: ModelStateWaking, ContainerID: model.ContainerID, RequiredMiB: required}, nil
}

// reservedMiB is the memory of woken models that a GPU sample taken at
// sampledAt (nil: unknown) does not show: the models being woken, and those
// that finished waking after the sample. A model that is not pinned may load
// on any GPU, so it counts on each.
func (service *ModelWakeService) reservedMiB(uuid string, sampledAt *time.Time) int {
	service.mu.Lock()
	defer service.mu.Unlock()
	reserved := 0
	for _, session := range service.sessions {
		if session.GPUUUID != "" && session.GPUUUID != uuid {
			continue
		}
		reserved += session.ReservedMiB
		if session.State != entity.ModelPowerWaking && service.now().Sub(session.heldSince) < processSampleMaxAge &&
			(sampledAt == nil || !sampledAt.After(session.heldSince)) {
			reserved += session.heldMiB
		}
	}
	return reserved
}

// availableMiB is the smallest free memory over the GPUs the container can
// use: its pinned GPU, or every GPU for an unpinned container (it may place
// its weights on any of them, cuda:0 first). The manager's admission ledger is
// also respected when it reports less than the device telemetry. The memory of
// the models being woken is subtracted: it is not in use yet, or only partly.
func (service *ModelWakeService) availableMiB(ctx context.Context, tenantID, pinnedUUID string) (int, error) {
	if service.GPUs == nil {
		return 0, &WakeCapacityError{}
	}
	snapshot, err := service.GPUs.Snapshot(ctx, tenantID)
	if err != nil {
		return 0, &WakeCapacityError{}
	}
	smallest := -1
	matched := 0
	for _, device := range snapshot.Devices {
		if pinnedUUID != "" && device.UUID != pinnedUUID {
			continue
		}
		matched++
		free, sampledAt, measured := deviceFreeMiB(device)
		if !measured {
			// Unmeasured GPU: refuse rather than risk an out-of-memory error
			// in the models already on it.
			return 0, &WakeCapacityError{}
		}
		if device.ManagerCapacityMiB > 0 && device.ManagerAvailableMiB < free {
			free = device.ManagerAvailableMiB
		}
		free -= service.reservedMiB(device.UUID, sampledAt)
		if free < 0 {
			free = 0
		}
		if smallest < 0 || free < smallest {
			smallest = free
		}
	}
	if matched == 0 || smallest < 0 {
		return 0, &WakeCapacityError{}
	}
	return smallest, nil
}

// deviceFreeMiB is a GPU's free memory: the device telemetry (sampled through a
// running container pinned to it), else, when every container on it sleeps,
// the manager's fresh per-process usage sample against the GPU's capacity.
func deviceFreeMiB(device GPUDeviceView) (int, *time.Time, bool) {
	if device.FreeMemoryMiB != nil {
		return *device.FreeMemoryMiB, device.TelemetrySampledAt, true
	}
	if device.ManagerCapacityMiB > 0 && device.ForeignMiB != nil && device.ManagedMiB != nil {
		free := device.ManagerCapacityMiB - *device.ForeignMiB - *device.ManagedMiB
		if free < 0 {
			free = 0
		}
		return free, device.ProcessSampledAt, true
	}
	return 0, nil, false
}

// Begin marks a use of a container (a prediction, a report rendering) as
// running; the returned function ends it. containerID is the canonical ID the
// caller resolved: names move from one container to another. Auto-sleep never
// stops a container in use, and the end of a use restarts its idle clock. ok
// is false while the container is being stopped or its wake failed: the
// request must not be sent. Uses are counted even before the sessions are
// known. The last use is stored by the next sweep, not here.
func (service *ModelWakeService) Begin(containerID string) (end func(), ok bool) {
	service.mu.Lock()
	defer service.mu.Unlock()
	if session := service.sessions[containerID]; session != nil &&
		session.State != entity.ModelPowerRunning && session.State != entity.ModelPowerWaking {
		return func() {}, false
	}
	return service.useLocked(containerID), true
}

// useLocked counts a use; the returned function ends it.
func (service *ModelWakeService) useLocked(containerID string) func() {
	use := service.uses[containerID]
	if use == nil {
		if service.uses == nil {
			service.uses = map[string]*modelUse{}
		}
		use = &modelUse{}
		service.uses[containerID] = use
	}
	use.active++
	service.usedLocked(containerID, use)
	return sync.OnceFunc(func() {
		service.mu.Lock()
		defer service.mu.Unlock()
		use.active--
		service.usedLocked(containerID, use)
		if use.active == 0 && service.sessionsKnown {
			delete(service.uses, containerID)
		}
	})
}

func (service *ModelWakeService) usedLocked(containerID string, use *modelUse) {
	use.last = service.now()
	if session := service.sessions[containerID]; session != nil {
		session.LastUsedAt, session.touched = use.last, true
	}
}

func (service *ModelWakeService) inUseLocked(containerID string) bool {
	use := service.uses[containerID]
	return use != nil && use.active > 0
}

func containerStart(info dockerTypes.GetContainerInfoResult) time.Time {
	return info.StartedAt.Truncate(time.Microsecond) // what Postgres keeps
}

// covers reports whether a container that is not stopped still runs on the
// start of this session: the recorded one or, before it is recorded, one within
// our own confirmed start call. Any other start (an administrator, a dispatch,
// the docker CLI, Docker's restart policy, a host restart) is not provably ours
// and the container is not ours to stop.
func (session *wakeSession) covers(info dockerTypes.GetContainerInfoResult) bool {
	if session.StartedAt != nil {
		return containerStart(info).Equal(*session.StartedAt)
	}
	return !session.startedTo.IsZero() && !info.StartedAt.Before(session.startedFrom) &&
		!info.StartedAt.After(session.startedTo) && !info.StartedAt.Equal(session.startedBefore)
}

func (session *wakeSession) recordStart(info dockerTypes.GetContainerInfoResult) {
	if started := containerStart(info); session.StartedAt == nil || !started.Equal(*session.StartedAt) {
		session.StartedAt, session.touched = &started, true
	}
}

// settle waits while a transition of the container's session is being stored or
// an administrator is acting on the container.
func (service *ModelWakeService) settle(ctx context.Context, containerID string) {
	service.waitFor(ctx, modelPowerStoreTimeout+time.Second, func() bool {
		session := service.sessions[containerID]
		return (session == nil || !session.moving) && !service.operatorActiveLocked(containerID)
	})
}

// waitFor polls done, called with mu held, until it is true.
func (service *ModelWakeService) waitFor(ctx context.Context, limit time.Duration, done func() bool) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		service.mu.Lock()
		ok := done()
		service.mu.Unlock()
		if ok {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Hold marks a use of a container for a run that is already accepted (a
// dispatch). Unlike Begin it is not refused: it waits for the end of a stop in
// progress, after which the caller starts the container again. ok is false only
// when that stop does not end.
func (service *ModelWakeService) Hold(ctx context.Context, containerID string) (end func(), ok bool) {
	end = func() {}
	ok = service.waitFor(ctx, stopTimeout, func() bool {
		if session := service.sessions[containerID]; session != nil && session.stopping {
			return false
		}
		end = service.useLocked(containerID)
		return true
	})
	return end, ok
}

// operatorWait is how long an administrator's action waits for a start or stop
// of the wake service that is already with Docker.
const operatorWait = 30 * time.Second

func (service *ModelWakeService) operatorActiveLocked(containerID string) bool {
	actions := service.operators[containerID]
	return actions != nil && actions.active > 0
}

// TakeOver ends the wake session of a container an administrator starts,
// restarts, stops or removes: from then on it is always on until it is woken
// from the viewer or put under auto-sleep again. Until done is called nothing
// is woken, adopted or put to sleep in that container, so the administrator's
// action and ours never overlap.
//
// ModelGoingToSleep: a start or stop of ours is still with Docker, the action
// must not go ahead. InferenceUpgradeUnavailable: the stored session may still
// exist; the container is only safe from it once it has a new start time. The
// container stays reserved in that case, and done must be called in every case.
func (service *ModelWakeService) TakeOver(ctx context.Context, containerID string) (done func(), err error) {
	service.mu.Lock()
	if service.operators == nil {
		service.operators = map[string]*operatorActions{}
	}
	actions := service.operators[containerID]
	if actions == nil {
		actions = &operatorActions{}
		service.operators[containerID] = actions
	}
	actions.active++
	actions.begun++
	service.mu.Unlock()
	done = sync.OnceFunc(func() {
		service.mu.Lock()
		actions.active--
		service.mu.Unlock()
	})
	unavailable := errors.New(apiError.InferenceUpgradeUnavailable)
	if err := service.restore(ctx); err != nil {
		return done, unavailable
	}
	for range 3 {
		if !service.waitFor(ctx, operatorWait, func() bool {
			session := service.sessions[containerID]
			return session == nil || !session.moving && !session.stopping && !session.starting
		}) {
			done()
			return done, errors.New(apiError.ModelGoingToSleep)
		}
		session := service.sessionOf(containerID)
		if session == nil && service.Store != nil {
			// The row can be one this process does not know.
			if err := service.reload(ctx, containerID); err != nil {
				return done, unavailable
			}
			session = service.sessionOf(containerID)
		}
		if session == nil || service.move(ctx, session, entity.ModelPowerSleeping, "taken over by an administrator", nil) {
			return done, nil
		}
	}
	return done, unavailable
}

func (service *ModelWakeService) sessionOf(containerID string) *wakeSession {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.sessions[containerID]
}

// Adopt puts a running container without a wake session under auto-sleep, on
// an administrator's request: for example a model that a version of api-pacs
// without stored sessions woke. Nothing else can tell such a container from an
// always-on one. Its idle clock starts now. An administrator's action on the
// container that begins meanwhile wins.
func (service *ModelWakeService) Adopt(ctx context.Context, tenantID, userID, registrationID string) error {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(registrationID) == "" {
		return errors.New(apiError.InvalidPayload)
	}
	if service.Models == nil || service.Docker == nil {
		return errors.New(apiError.InferenceUpgradeUnavailable)
	}
	model, err := service.Models.SelectInferenceModelByID(ctx, registrationID)
	if err != nil {
		return err
	}
	if model.TenantID != tenantID || strings.TrimSpace(model.ContainerID) == "" {
		return errors.New(apiError.MissingRecord)
	}
	if err := service.restore(ctx); err != nil {
		return errors.New(apiError.InferenceUpgradeUnavailable)
	}
	if service.RefuseLifecycle != nil {
		if err := service.RefuseLifecycle(ctx); err != nil {
			return err
		}
	}
	service.admission.Lock()
	defer service.admission.Unlock()
	service.settle(ctx, model.ContainerID)
	service.mu.Lock()
	begun := 0
	if actions := service.operators[model.ContainerID]; actions != nil {
		begun = actions.begun
	}
	service.mu.Unlock()
	noOperator := func() bool {
		actions := service.operators[model.ContainerID]
		return actions == nil || actions.active == 0 && actions.begun == begun
	}
	// The second round is for a session that had to end first, or that another
	// process opened.
	for range 2 {
		info, err := service.getContainer(ctx, model.ContainerID)
		if err != nil || info.ID != model.ContainerID {
			return errors.New(apiError.DockerError)
		}
		if info.Lifecycle != dockerTypes.LifecycleRunning || info.StartedAt.IsZero() {
			return errors.New(apiError.InferenceModelUnavailable)
		}
		service.mu.Lock()
		old := service.sessions[model.ContainerID]
		covered := old != nil && (old.starting || old.stopping || old.covers(info))
		sleeps := covered && old.State == entity.ModelPowerRunning && !old.stopping && !old.moving
		service.mu.Unlock()
		if sleeps {
			return nil
		}
		if covered {
			return errors.New(apiError.InferenceModelUnavailable)
		}
		if old != nil && !service.move(ctx, old, entity.ModelPowerSleeping, "container started by somebody else", nil) {
			continue
		}
		now, started := service.now(), containerStart(info)
		session := &wakeSession{ModelPowerSession: entity.ModelPowerSession{
			ContainerID: model.ContainerID, TenantID: tenantID, RegistrationID: model.ID,
			ModelName: strings.TrimPrefix(info.Name, "/"), GPUUUID: info.GPUUUID, State: entity.ModelPowerSleeping,
			StateSince: now, WokenBy: userID, WokenAt: now, LastUsedAt: now, StartedAt: &started,
		}}
		if service.move(ctx, session, entity.ModelPowerRunning, "adopted by an administrator", noOperator) {
			return nil
		}
	}
	return errors.New(apiError.InferenceUpgradeUnavailable)
}

const (
	// wakePollInterval is how often a model being woken is asked if it answers.
	wakePollInterval = 5 * time.Second
	// unavailableHold keeps a failed wake visible before its container is
	// stopped and the model can be woken again.
	unavailableHold = 30 * time.Second
	readyTimeout    = 3 * time.Second
	// inspectTimeout and stopTimeout keep a hanging Docker call from blocking
	// the loop. A stop takes at least the container's grace period (10 s
	// unless configured).
	inspectTimeout = 10 * time.Second
	stopTimeout    = 2 * time.Minute
	usageTimeout   = 5 * time.Second
	// runningCheckInterval is how often the container of a running woken model
	// is inspected before its idle deadline, to end the session of one that was
	// stopped, removed or started again.
	runningCheckInterval = 10 * time.Minute
)

// Run drives the timed exits: waking -> running or unavailable, idle running
// -> idle_stopping -> sleeping, unavailable -> sleeping. A tick with no model
// waking and no sweep due reads memory only. All stops happen in this loop.
func (service *ModelWakeService) Run(ctx context.Context) {
	if service.Docker == nil {
		return
	}
	ticker := time.NewTicker(wakePollInterval)
	defer ticker.Stop()
	for {
		service.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (service *ModelWakeService) sweepInterval() time.Duration {
	if interval := service.IdleTimeout / 4; interval > 0 && interval < time.Minute {
		return interval
	}
	return time.Minute
}

func (service *ModelWakeService) tick(ctx context.Context) {
	if err := service.restore(ctx); err != nil {
		if now := service.now(); now.Sub(service.lastSweep) >= service.sweepInterval() {
			service.lastSweep = now
			log.Printf("[model-power] wake sessions unreadable (migration 000028?), nothing is woken or put to sleep: %v", err)
		}
		return
	}
	service.checkWaking(ctx)
	if now := service.now(); now.Sub(service.lastSweep) >= service.sweepInterval() {
		service.lastSweep = now
		service.sweep(ctx)
	}
}

// inState lists the sessions in a state that no other step is changing.
func (service *ModelWakeService) inState(state entity.ModelPower) []*wakeSession {
	service.mu.Lock()
	defer service.mu.Unlock()
	var found []*wakeSession
	for _, session := range service.sessions {
		if session.State == state && !session.moving && !session.starting && !service.operatorActiveLocked(session.ContainerID) {
			found = append(found, session)
		}
	}
	return found
}

func (service *ModelWakeService) getContainer(ctx context.Context, containerID string) (dockerTypes.GetContainerInfoResult, error) {
	ctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	return service.Docker.GetContainerInfo(ctx, containerID)
}

func (service *ModelWakeService) stopContainer(ctx context.Context, containerID string) error {
	ctx, cancel := context.WithTimeout(ctx, stopTimeout)
	defer cancel()
	if err := service.Docker.StopContainer(ctx, containerID); err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}

// endIfNotOurs ends the session of a container that was started again by
// somebody else.
func (service *ModelWakeService) endIfNotOurs(ctx context.Context, session *wakeSession, info dockerTypes.GetContainerInfoResult) bool {
	if info.Lifecycle == dockerTypes.LifecycleStopped {
		return false
	}
	service.mu.Lock()
	ours := session.covers(info)
	if ours {
		session.recordStart(info)
	}
	service.mu.Unlock()
	if !ours {
		service.move(ctx, session, entity.ModelPowerSleeping, "container started by somebody else, always on from now", nil)
	}
	return !ours
}

// inspect returns the lifecycle of a session's container; a container that no
// longer exists counts as stopped.
func (service *ModelWakeService) inspect(ctx context.Context, session *wakeSession) (dockerTypes.GetContainerInfoResult, bool) {
	info, err := service.getContainer(ctx, session.ContainerID)
	if errdefs.IsNotFound(err) {
		return dockerTypes.GetContainerInfoResult{Lifecycle: dockerTypes.LifecycleStopped}, true
	}
	if err != nil {
		log.Printf("[model-power] inspection of %s failed, retried later: %v", session.ModelName, err)
		return dockerTypes.GetContainerInfoResult{}, false
	}
	return info, true
}

// checkWaking moves the models being woken on: running once they answer,
// unavailable when the container exited or the timeout passed.
func (service *ModelWakeService) checkWaking(ctx context.Context) {
	timeout := service.WakeTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	for _, session := range service.inState(entity.ModelPowerWaking) {
		info, inspected := service.inspect(ctx, session)
		if inspected && info.Lifecycle == dockerTypes.LifecycleStopped {
			service.move(ctx, session, entity.ModelPowerUnavailable, "container exited while starting", nil)
			continue
		}
		if inspected && service.endIfNotOurs(ctx, session, info) {
			continue
		}
		if inspected && info.Lifecycle == dockerTypes.LifecycleRunning && service.answers(ctx, info.Name) {
			service.move(ctx, session, entity.ModelPowerRunning, "model answers", nil)
			continue
		}
		service.move(ctx, session, entity.ModelPowerUnavailable, "wake timed out", func() bool {
			return !service.inUseLocked(session.ContainerID) && service.now().Sub(session.StateSince) >= timeout
		})
	}
}

func (service *ModelWakeService) answers(ctx context.Context, name string) bool {
	if service.Ready == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	return service.Ready(ctx, strings.TrimPrefix(name, "/"))
}

// sweep stores the last uses, stops idle woken models, and finishes stops and
// failed wakes that are still open (also those of a previous process).
func (service *ModelWakeService) sweep(ctx context.Context) {
	service.storeLastUses(ctx)
	running := service.inState(entity.ModelPowerRunning)
	for _, session := range service.inState(entity.ModelPowerIdleStopping) {
		service.finishStop(ctx, session)
	}
	for _, session := range service.inState(entity.ModelPowerUnavailable) {
		service.retireUnavailable(ctx, session)
	}
	service.sleepIdle(ctx, running)
}

func (service *ModelWakeService) storeLastUses(ctx context.Context) {
	if service.Store == nil {
		return
	}
	service.mu.Lock()
	var used []*wakeSession
	var stored []entity.ModelPowerSession
	for _, session := range service.sessions {
		if service.inUseLocked(session.ContainerID) {
			session.LastUsedAt, session.touched = service.now(), true
		}
		if session.touched {
			session.touched = false
			used, stored = append(used, session), append(stored, session.ModelPowerSession)
		}
	}
	service.mu.Unlock()
	for index, session := range stored {
		storeCtx, cancel := context.WithTimeout(ctx, modelPowerStoreTimeout)
		err := service.Store.TouchModelPowerSession(storeCtx, session)
		cancel()
		if err != nil {
			log.Printf("[model-power] last use of %s not stored, retried later: %v", session.ModelName, err)
			service.mu.Lock()
			used[index].touched = true
			service.mu.Unlock()
		}
	}
}

// deploymentRuns reports that containers must be left alone for now.
func (service *ModelWakeService) deploymentRuns(ctx context.Context) bool {
	return service.RefuseLifecycle != nil && service.RefuseLifecycle(ctx) != nil
}

// inUse asks the two places that know of runs Begin does not see: the model's
// own runtime and the stored executions (a waiting or preprocessing run, a
// dispatch that calls the model directly). An unknown answer counts as in use.
//
// The executions come last: a viewer run is counted by Begin until its
// execution is stored, so while new uses are refused (idle_stopping) a run that
// is not counted here is already stored when they are read.
func (service *ModelWakeService) inUse(ctx context.Context, session *wakeSession, containerName string) bool {
	service.mu.Lock()
	row, busy := session.ModelPowerSession, service.inUseLocked(session.ContainerID)
	service.mu.Unlock()
	if busy {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	if service.Activity != nil {
		activity, err := service.Activity(ctx, strings.TrimPrefix(containerName, "/"))
		if service.activeNow(session, row, activity, err) {
			return true
		}
	}
	if service.Runs == nil {
		return false
	}
	waiting, err := service.Runs(ctx, row)
	if err != nil {
		log.Printf("[model-power] %s kept: its runs are unknown: %v", row.ModelName, err)
	}
	return err != nil || waiting
}

// activeNow judges what the model's runtime answered.
func (service *ModelWakeService) activeNow(session *wakeSession, row entity.ModelPowerSession, activity ModelActivity, err error) bool {
	if row.State == entity.ModelPowerUnavailable {
		// It never answered: only a prediction it reports holds it.
		return err == nil && activity.Predicting
	}
	if err != nil {
		log.Printf("[model-power] %s kept: its runtime state is unknown: %v", row.ModelName, err)
		return true
	}
	if activity.LastUsedAt.After(row.LastUsedAt) {
		service.mu.Lock()
		if activity.LastUsedAt.After(session.LastUsedAt) {
			session.LastUsedAt, session.touched = activity.LastUsedAt, true
		}
		service.mu.Unlock()
		if service.now().Sub(activity.LastUsedAt) < service.IdleTimeout {
			return true
		}
	}
	return activity.Predicting || activity.Changing
}

// claimStop marks a session as being stopped, unless it is in use or an
// administrator is acting on the container. Until stopDone a wake is told the
// model goes to sleep and administrators' actions wait.
func (service *ModelWakeService) claimStop(session *wakeSession) bool {
	service.mu.Lock()
	defer service.mu.Unlock()
	if session.stopping || service.operatorActiveLocked(session.ContainerID) || service.inUseLocked(session.ContainerID) ||
		service.sessions[session.ContainerID] != session {
		return false
	}
	session.stopping = true
	return true
}

func (service *ModelWakeService) stopDone(session *wakeSession) {
	service.mu.Lock()
	session.stopping = false
	service.mu.Unlock()
}

// sleepIdle stops woken models after IdleTimeout without a use. Only
// containers with a wake session, still on the start of that session, are ever
// stopped. A container that cannot be stopped now keeps its session, so a
// later sweep retries.
func (service *ModelWakeService) sleepIdle(ctx context.Context, running []*wakeSession) {
	for _, session := range running {
		idle := func() bool {
			return service.IdleTimeout > 0 && !service.inUseLocked(session.ContainerID) &&
				service.now().Sub(session.LastUsedAt) >= service.IdleTimeout
		}
		service.mu.Lock()
		due := idle()
		if session.checkedAt.IsZero() {
			session.checkedAt = session.StateSince
		}
		check := due || service.now().Sub(session.checkedAt) >= runningCheckInterval
		if check {
			session.checkedAt = service.now()
		}
		service.mu.Unlock()
		if !check {
			continue
		}
		info, inspected := service.inspect(ctx, session)
		if !inspected {
			continue
		}
		if info.Lifecycle == dockerTypes.LifecycleStopped {
			service.move(ctx, session, entity.ModelPowerSleeping, "container found stopped", nil)
			continue
		}
		if service.endIfNotOurs(ctx, session, info) || !due ||
			info.Lifecycle != dockerTypes.LifecycleRunning && info.Lifecycle != dockerTypes.LifecycleStarting ||
			service.deploymentRuns(ctx) || service.inUse(ctx, session, info.Name) {
			continue
		}
		// The idle check and the new state are one locked step: a use admitted
		// by Begin either comes first (the model is not stopped) or is refused
		// (it never runs on a container being stopped).
		if service.move(ctx, session, entity.ModelPowerIdleStopping, "idle", idle) {
			service.finishStop(ctx, session)
		}
	}
}

// finishStop takes a model from idle_stopping to sleeping, or back to running
// when it is in use after all or its container cannot be stopped. New uses are
// refused in idle_stopping, so its checks are final.
func (service *ModelWakeService) finishStop(ctx context.Context, session *wakeSession) {
	if !service.claimStop(session) {
		service.move(ctx, session, entity.ModelPowerRunning, "still in use", nil)
		return
	}
	defer service.stopDone(session)
	info, inspected := service.inspect(ctx, session)
	if !inspected {
		return
	}
	if info.Lifecycle != dockerTypes.LifecycleStopped {
		if service.endIfNotOurs(ctx, session, info) {
			return
		}
		if service.deploymentRuns(ctx) || service.inUse(ctx, session, info.Name) {
			service.move(ctx, session, entity.ModelPowerRunning, "still in use", nil)
			return
		}
		// The checks above take seconds: is it still our start?
		if info, inspected = service.inspect(ctx, session); !inspected || service.endIfNotOurs(ctx, session, info) {
			return
		}
		if err := service.stopContainer(ctx, session.ContainerID); err != nil {
			log.Printf("[model-wake] auto-sleep of %s failed, retried later: %v", session.ModelName, err)
			if !errors.Is(err, context.DeadlineExceeded) { // else Docker may still be stopping it
				service.move(ctx, session, entity.ModelPowerRunning, "stop failed", nil)
			}
			return
		}
	}
	service.move(ctx, session, entity.ModelPowerSleeping, "stopped", nil)
}

// retireUnavailable stops the container of a failed wake, which may hold GPU
// memory without ever answering, and ends the session.
func (service *ModelWakeService) retireUnavailable(ctx context.Context, session *wakeSession) {
	service.mu.Lock()
	held := service.now().Sub(session.StateSince) < unavailableHold
	service.mu.Unlock()
	if held || !service.claimStop(session) {
		return
	}
	defer service.stopDone(session)
	info, inspected := service.inspect(ctx, session)
	if !inspected {
		return
	}
	if info.Lifecycle != dockerTypes.LifecycleStopped {
		if service.endIfNotOurs(ctx, session, info) || service.deploymentRuns(ctx) ||
			service.inUse(ctx, session, info.Name) {
			return
		}
		if info, inspected = service.inspect(ctx, session); !inspected || service.endIfNotOurs(ctx, session, info) {
			return
		}
		if err := service.stopContainer(ctx, session.ContainerID); err != nil {
			log.Printf("[model-power] stop of unavailable %s failed, retried later: %v", session.ModelName, err)
			return
		}
	}
	service.move(ctx, session, entity.ModelPowerSleeping, "reconciled", nil)
}

// String describes the settings for the start-up log.
func (service *ModelWakeService) String() string {
	return fmt.Sprintf("default_gpu_mib=%d margin_mib=%d idle=%s timeout=%s rate=%s per_model=%d", service.DefaultGPUMiB, service.MarginMiB, service.IdleTimeout, service.WakeTimeout, service.RateWindow, len(service.PerModelGPUMiB))
}
