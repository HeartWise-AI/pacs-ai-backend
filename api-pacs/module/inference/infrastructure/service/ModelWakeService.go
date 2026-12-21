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
		StartContainer(ctx context.Context, containerID string) error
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

	mu          sync.Mutex
	sessions    map[string]*wakeSession
	lastWake    map[string]time.Time
	transitions map[string]int
	lastSweep   time.Time
}

// wakeSession is a stored session plus what only this process knows. Its
// fields are guarded by ModelWakeService.mu.
type wakeSession struct {
	entity.ModelPowerSession
	// active counts the running predictions.
	active int
	// starting: this process is inside Docker's start call.
	starting bool
	// moving: a transition is being stored.
	moving bool
	// touched: LastUsedAt is newer than the stored one.
	touched bool
}

// WakeRequest identifies the model to wake. ModelGPUMiB is the memory the
// model declares (model-info resources), zero when it declares none.
type WakeRequest struct {
	TenantID       string
	UserID         string
	RegistrationID string
	ModelID        string
	ModelGPUMiB    int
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
	startErr := service.Docker.StartContainer(startCtx, model.ContainerID)
	service.mu.Lock()
	session.starting = false
	service.mu.Unlock()
	if startErr != nil {
		service.move(ctx, session, entity.ModelPowerUnavailable, "start failed", nil)
		return WakeResult{}, errors.New(apiError.DockerError)
	}
	return result, nil
}

func (service *ModelWakeService) wakeInProgress(containerID string) (WakeResult, bool) {
	service.mu.Lock()
	defer service.mu.Unlock()
	session := service.sessions[containerID]
	if session == nil || session.State != entity.ModelPowerWaking {
		return WakeResult{}, false
	}
	return WakeResult{State: ModelStateWaking, ContainerID: containerID, RequiredMiB: session.ReservedMiB}, true
}

// admitWake decides on a wake and stores its session with the GPU
// reservation. A nil session without an error means there is nothing to start.
func (service *ModelWakeService) admitWake(ctx context.Context, model entity.InferenceModel, request WakeRequest) (*wakeSession, WakeResult, error) {
	service.admission.Lock()
	defer service.admission.Unlock()
	if result, waking := service.wakeInProgress(model.ContainerID); waking {
		return nil, result, nil
	}
	info, err := service.Docker.GetContainerInfo(ctx, model.ContainerID)
	if err != nil || info.ID != model.ContainerID {
		return nil, WakeResult{}, errors.New(apiError.DockerError)
	}
	service.mu.Lock()
	old := service.sessions[model.ContainerID]
	service.mu.Unlock()
	if old != nil && info.Lifecycle == dockerTypes.LifecycleStopped {
		// Stopped by somebody else, or after a failed start: that session is over.
		service.move(ctx, old, entity.ModelPowerSleeping, "container found stopped", nil)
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
	if !service.move(ctx, session, entity.ModelPowerWaking, "wake", nil) {
		// Another api-pacs process woke it first, or the store does not answer:
		// a container without a stored session would never sleep again.
		if result, waking := service.wakeInProgress(model.ContainerID); waking {
			return nil, result, nil
		}
		return nil, WakeResult{}, errors.New(apiError.InferenceUpgradeUnavailable)
	}
	log.Printf("[model-wake] starting tenant=%s user=%s model=%s container=%.12s required_mib=%d available_mib=%d idle_stop=%s",
		request.TenantID, request.UserID, model.Name, model.ContainerID, required, available, service.IdleTimeout)
	return session, WakeResult{State: ModelStateWaking, ContainerID: model.ContainerID, RequiredMiB: required}, nil
}

// reservedMiB is the memory held on a GPU by the models being woken. A model
// that is not pinned may load on any GPU, so it counts on each.
func (service *ModelWakeService) reservedMiB(uuid string) int {
	service.mu.Lock()
	defer service.mu.Unlock()
	reserved := 0
	for _, session := range service.sessions {
		if session.GPUUUID == "" || session.GPUUUID == uuid {
			reserved += session.ReservedMiB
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
		free, measured := deviceFreeMiB(device)
		if !measured {
			// Unmeasured GPU: refuse rather than risk an out-of-memory error
			// in the models already on it.
			return 0, &WakeCapacityError{}
		}
		if device.ManagerCapacityMiB > 0 && device.ManagerAvailableMiB < free {
			free = device.ManagerAvailableMiB
		}
		free -= service.reservedMiB(device.UUID)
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
func deviceFreeMiB(device GPUDeviceView) (int, bool) {
	if device.FreeMemoryMiB != nil {
		return *device.FreeMemoryMiB, true
	}
	if device.ManagerCapacityMiB > 0 && device.ForeignMiB != nil && device.ManagedMiB != nil {
		free := device.ManagerCapacityMiB - *device.ForeignMiB - *device.ManagedMiB
		if free < 0 {
			free = 0
		}
		return free, true
	}
	return 0, false
}

// Begin marks a prediction on a woken container as running; the returned
// function ends it. Auto-sleep never stops a container with a running
// prediction, and the end of one restarts its idle clock. ok is false while
// the container is being stopped or its wake failed: the prediction must not
// be sent. The last use is stored by the next sweep, not here.
func (service *ModelWakeService) Begin(ref string) (end func(), ok bool) {
	service.mu.Lock()
	defer service.mu.Unlock()
	session := service.sessionLocked(ref)
	if session == nil {
		return func() {}, true
	}
	if session.State != entity.ModelPowerRunning && session.State != entity.ModelPowerWaking {
		return func() {}, false
	}
	session.active++
	session.LastUsedAt, session.touched = service.now(), true
	return func() {
		service.mu.Lock()
		defer service.mu.Unlock()
		if session.active > 0 {
			session.active--
		}
		session.LastUsedAt, session.touched = service.now(), true
	}, true
}

func (service *ModelWakeService) sessionLocked(ref string) *wakeSession {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "/")
	if ref == "" {
		return nil
	}
	for id, session := range service.sessions {
		if id == ref || strings.HasPrefix(id, ref) && len(ref) >= 12 || strings.EqualFold(session.ModelName, ref) {
			return session
		}
	}
	return nil
}

// StoppedByOperator ends the session of a running model an administrator
// stopped, so a later manual start is not put to sleep.
func (service *ModelWakeService) StoppedByOperator(ctx context.Context, containerID string) {
	service.mu.Lock()
	session := service.sessions[containerID]
	service.mu.Unlock()
	if session != nil {
		service.move(ctx, session, entity.ModelPowerSleeping, "stopped by an administrator", nil)
	}
}

const (
	// wakePollInterval is how often a model being woken is asked if it answers.
	wakePollInterval = 5 * time.Second
	// unavailableHold keeps a failed wake visible before its container is
	// stopped and the model can be woken again.
	unavailableHold = 30 * time.Second
	readyTimeout    = 3 * time.Second
)

// Run drives the timed exits: waking -> running or unavailable, idle running
// -> idle_stopping -> sleeping, unavailable -> sleeping. A tick with no model
// waking and no sweep due reads memory only.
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
		if session.State == state && !session.moving && !session.starting {
			found = append(found, session)
		}
	}
	return found
}

// inspect returns the lifecycle of a session's container; a container that no
// longer exists counts as stopped.
func (service *ModelWakeService) inspect(ctx context.Context, session *wakeSession) (dockerTypes.GetContainerInfoResult, bool) {
	info, err := service.Docker.GetContainerInfo(ctx, session.ContainerID)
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
		if inspected && info.Lifecycle == dockerTypes.LifecycleRunning && service.answers(ctx, info.Name) {
			service.move(ctx, session, entity.ModelPowerRunning, "model answers", nil)
			continue
		}
		service.move(ctx, session, entity.ModelPowerUnavailable, "wake timed out", func() bool {
			return session.active == 0 && service.now().Sub(session.StateSince) >= timeout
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
	for _, session := range service.inState(entity.ModelPowerIdleStopping) {
		service.finishStop(ctx, session)
	}
	for _, session := range service.inState(entity.ModelPowerUnavailable) {
		service.retireUnavailable(ctx, session)
	}
	service.sleepIdle(ctx)
}

func (service *ModelWakeService) storeLastUses(ctx context.Context) {
	if service.Store == nil {
		return
	}
	service.mu.Lock()
	var used []*wakeSession
	var stored []entity.ModelPowerSession
	for _, session := range service.sessions {
		if session.active > 0 {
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

// sleepIdle stops woken models after IdleTimeout without a prediction. Only
// containers with a wake session are ever stopped. A container that cannot be
// stopped now keeps its session, so a later sweep retries.
func (service *ModelWakeService) sleepIdle(ctx context.Context) {
	if service.IdleTimeout <= 0 {
		return
	}
	for _, session := range service.inState(entity.ModelPowerRunning) {
		idle := func() bool {
			return session.active == 0 && service.now().Sub(session.LastUsedAt) >= service.IdleTimeout
		}
		service.mu.Lock()
		due := idle()
		service.mu.Unlock()
		if !due {
			continue
		}
		info, inspected := service.inspect(ctx, session)
		if !inspected {
			continue
		}
		switch info.Lifecycle {
		case dockerTypes.LifecycleStopped:
			service.move(ctx, session, entity.ModelPowerSleeping, "container found stopped", nil)
		case dockerTypes.LifecycleRunning, dockerTypes.LifecycleStarting:
			// The idle check and the new state are one locked step: a prediction
			// admitted by Begin either comes first (the model is not stopped) or
			// is refused (it never runs on a container being stopped).
			if !service.deploymentRuns(ctx) && service.move(ctx, session, entity.ModelPowerIdleStopping, "idle", idle) {
				service.finishStop(ctx, session)
			}
		}
	}
}

// finishStop takes a model from idle_stopping to sleeping, or back to running
// when its container cannot be stopped.
func (service *ModelWakeService) finishStop(ctx context.Context, session *wakeSession) {
	if err := service.Docker.StopContainer(ctx, session.ContainerID); err != nil && !errdefs.IsNotFound(err) {
		log.Printf("[model-wake] auto-sleep of %s failed, retried later: %v", session.ModelName, err)
		service.move(ctx, session, entity.ModelPowerRunning, "stop failed", nil)
		return
	}
	service.move(ctx, session, entity.ModelPowerSleeping, "stopped", nil)
}

// retireUnavailable stops the container of a failed wake, which may hold GPU
// memory without ever answering, and ends the session.
func (service *ModelWakeService) retireUnavailable(ctx context.Context, session *wakeSession) {
	service.mu.Lock()
	held := service.now().Sub(session.StateSince) < unavailableHold
	service.mu.Unlock()
	if held {
		return
	}
	info, inspected := service.inspect(ctx, session)
	if !inspected {
		return
	}
	if info.Lifecycle != dockerTypes.LifecycleStopped {
		if service.deploymentRuns(ctx) {
			return
		}
		if err := service.Docker.StopContainer(ctx, session.ContainerID); err != nil && !errdefs.IsNotFound(err) {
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
