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

	// DefaultGPUMiB is the GPU memory a model needs when nothing better is
	// known; PerModelGPUMiB overrides it by registration name or model-info id.
	DefaultGPUMiB  int
	PerModelGPUMiB map[string]int
	// MarginMiB is kept free on every GPU the model can use.
	MarginMiB int
	// IdleTimeout stops a woken model this long after its last prediction.
	// Zero disables auto-sleep.
	IdleTimeout time.Duration
	// RateWindow is the minimum time between two wake requests of one user
	// for one model.
	RateWindow time.Duration
	Now        func() time.Time

	mu       sync.Mutex
	sessions map[string]*wakeSession
	lastWake map[string]time.Time
}

type wakeSession struct {
	containerID string
	name        string
	tenantID    string
	lastUsed    time.Time
	active      int
	// stopping: auto-sleep chose this idle container and is stopping it; new
	// predictions are refused until the stop is done or abandoned.
	stopping bool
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
// PACS_AI_MODEL_WAKE_IDLE_MINUTES (60; 0 disables auto-sleep) and
// PACS_AI_MODEL_WAKE_RATE_SECONDS (30).
func NewModelWakeServiceFromEnv() *ModelWakeService {
	service := &ModelWakeService{
		DefaultGPUMiB: envInt("PACS_AI_MODEL_WAKE_DEFAULT_GPU_MIB", 10240),
		MarginMiB:     envInt("PACS_AI_MODEL_WAKE_GPU_MARGIN_MIB", 1024),
		IdleTimeout:   time.Duration(envInt("PACS_AI_MODEL_WAKE_IDLE_MINUTES", 60)) * time.Minute,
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
// has room for it. It is idempotent: a running or starting container is
// reported as such and not touched.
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
	info, err := service.Docker.GetContainerInfo(ctx, model.ContainerID)
	if err != nil || info.ID != model.ContainerID {
		return WakeResult{}, errors.New(apiError.DockerError)
	}
	switch info.Lifecycle {
	case dockerTypes.LifecycleRunning:
		return WakeResult{State: ModelStateRunning, ContainerID: info.ID}, nil
	case dockerTypes.LifecycleStarting:
		return WakeResult{State: ModelStateWaking, ContainerID: info.ID}, nil
	case dockerTypes.LifecycleStopped:
	default:
		// Paused, stopping, degraded or unknown: an administrator's case.
		return WakeResult{}, errors.New(apiError.InferenceModelUnavailable)
	}

	rateKey := request.UserID + "|" + model.ID
	service.mu.Lock()
	if service.lastWake == nil {
		service.lastWake = map[string]time.Time{}
	}
	if last, ok := service.lastWake[rateKey]; ok && service.RateWindow > 0 && service.now().Sub(last) < service.RateWindow {
		service.mu.Unlock()
		return WakeResult{}, errors.New(apiError.ModelWakeRateLimited)
	}
	service.lastWake[rateKey] = service.now()
	if len(service.lastWake) > 4096 {
		service.lastWake = map[string]time.Time{rateKey: service.now()}
	}
	service.mu.Unlock()

	if service.RefuseLifecycle != nil {
		if err := service.RefuseLifecycle(ctx); err != nil {
			return WakeResult{}, err
		}
	}

	required := service.requiredMiB(model, request)
	available, err := service.availableMiB(ctx, request.TenantID, info.GPUUUID)
	if err != nil {
		return WakeResult{}, err
	}
	if available < required+service.MarginMiB {
		log.Printf("[model-wake] refused tenant=%s user=%s model=%s container=%.12s required_mib=%d available_mib=%d margin_mib=%d",
			request.TenantID, request.UserID, model.Name, model.ContainerID, required, available, service.MarginMiB)
		return WakeResult{}, &WakeCapacityError{RequiredMiB: required, AvailableMiB: available}
	}

	if err := service.Docker.StartContainer(ctx, model.ContainerID); err != nil {
		return WakeResult{}, errors.New(apiError.DockerError)
	}
	service.mu.Lock()
	if service.sessions == nil {
		service.sessions = map[string]*wakeSession{}
	}
	service.sessions[model.ContainerID] = &wakeSession{
		containerID: model.ContainerID, name: strings.TrimPrefix(info.Name, "/"), tenantID: request.TenantID, lastUsed: service.now(),
	}
	service.mu.Unlock()
	log.Printf("[model-wake] started tenant=%s user=%s model=%s container=%.12s required_mib=%d available_mib=%d idle_stop=%s",
		request.TenantID, request.UserID, model.Name, model.ContainerID, required, available, service.IdleTimeout)
	return WakeResult{State: ModelStateWaking, ContainerID: model.ContainerID, RequiredMiB: required}, nil
}

// availableMiB is the smallest free memory over the GPUs the container can
// use: its pinned GPU, or every GPU for an unpinned container (it may place
// its weights on any of them, cuda:0 first). The manager's admission ledger is
// also respected when it reports less than the device telemetry.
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
// auto-sleep is stopping the container: the prediction must not be sent.
func (service *ModelWakeService) Begin(ref string) (end func(), ok bool) {
	session := service.session(ref)
	if session == nil {
		return func() {}, true
	}
	service.mu.Lock()
	if session.stopping {
		service.mu.Unlock()
		return func() {}, false
	}
	session.active++
	session.lastUsed = service.now()
	service.mu.Unlock()
	return func() {
		service.mu.Lock()
		if session.active > 0 {
			session.active--
		}
		session.lastUsed = service.now()
		service.mu.Unlock()
	}, true
}

func (service *ModelWakeService) session(ref string) *wakeSession {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "/")
	if ref == "" {
		return nil
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	for id, session := range service.sessions {
		if id == ref || strings.HasPrefix(id, ref) && len(ref) >= 12 || strings.EqualFold(session.name, ref) {
			return session
		}
	}
	return nil
}

// RunIdleSleep stops woken containers after IdleTimeout without a prediction.
// Only containers this process woke are ever stopped.
func (service *ModelWakeService) RunIdleSleep(ctx context.Context) {
	if service.IdleTimeout <= 0 || service.Docker == nil {
		return
	}
	interval := service.IdleTimeout / 4
	if interval > time.Minute {
		interval = time.Minute
	}
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			service.sleepIdle(ctx)
		}
	}
}

func (service *ModelWakeService) sleepIdle(ctx context.Context) {
	// The choice and the "stopping" mark are one step under the lock, so a
	// prediction admitted by Begin either comes first (the container is not
	// chosen) or is refused (it never runs on a container being stopped).
	service.mu.Lock()
	due := make([]*wakeSession, 0)
	for _, session := range service.sessions {
		if !session.stopping && session.active == 0 && service.now().Sub(session.lastUsed) >= service.IdleTimeout {
			session.stopping = true
			due = append(due, session)
		}
	}
	service.mu.Unlock()
	for _, session := range due {
		forget := service.stopIdle(ctx, session)
		service.mu.Lock()
		session.stopping = false
		if forget {
			if current, ok := service.sessions[session.containerID]; ok && current == session {
				delete(service.sessions, session.containerID)
			}
		}
		service.mu.Unlock()
	}
}

// stopIdle stops one idle woken container. It reports whether the session can
// be forgotten: the container is stopped (by this sweep or otherwise). Any
// failure keeps the session, so a later tick retries.
func (service *ModelWakeService) stopIdle(ctx context.Context, session *wakeSession) bool {
	info, err := service.Docker.GetContainerInfo(ctx, session.containerID)
	if err != nil {
		log.Printf("[model-wake] auto-sleep of %s: inspection failed, retried later: %v", session.name, err)
		return false
	}
	if info.Lifecycle != dockerTypes.LifecycleRunning {
		return true
	}
	if service.RefuseLifecycle != nil && service.RefuseLifecycle(ctx) != nil {
		return false // a model deployment runs; retried on the next tick
	}
	if err := service.Docker.StopContainer(ctx, session.containerID); err != nil {
		log.Printf("[model-wake] auto-sleep of %s failed, retried later: %v", session.name, err)
		return false
	}
	log.Printf("[model-wake] auto-sleep tenant=%s model=%s container=%.12s idle=%s", session.tenantID, session.name, session.containerID, service.IdleTimeout)
	return true
}

// String describes the settings for the start-up log.
func (service *ModelWakeService) String() string {
	return fmt.Sprintf("default_gpu_mib=%d margin_mib=%d idle=%s rate=%s per_model=%d", service.DefaultGPUMiB, service.MarginMiB, service.IdleTimeout, service.RateWindow, len(service.PerModelGPUMiB))
}
