package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"time"

	"api-pacs/infrastructures/providers/api/dockerinference"
	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// ModelPowerStore keeps wake sessions across api-pacs restarts.
type ModelPowerStore interface {
	LoadModelPowerSessions(ctx context.Context) ([]entity.ModelPowerSession, error)
	// MoveModelPowerSession stores session.State if the stored session is still
	// in state from (no stored session = sleeping); false when it is not.
	MoveModelPowerSession(ctx context.Context, from entity.ModelPower, session entity.ModelPowerSession) (bool, error)
	// AdoptModelPowerSession opens a session for a container that already runs;
	// false when it has one.
	AdoptModelPowerSession(ctx context.Context, session entity.ModelPowerSession) (bool, error)
	TouchModelPowerSession(ctx context.Context, session entity.ModelPowerSession) error
}

// ModelPowerReader answers the power state of an already inspected container
// and counts the uses of one, so it is not stopped meanwhile.
type ModelPowerReader interface {
	Begin(containerID string) (end func(), ok bool)
	PowerOf(containerID string, lifecycle dockerTypes.Lifecycle) entity.ModelPower
}

const modelPowerStoreTimeout = 5 * time.Second

// modelPowerFrom is the only mapping of a Docker container state to a
// ModelPower. session is the state of the container's wake session, empty when
// there is none. Docker cannot tell a model that still loads or a stop in
// progress from a running one; the session can.
func modelPowerFrom(lifecycle dockerTypes.Lifecycle, session entity.ModelPower) entity.ModelPower {
	var observed entity.ModelPower
	switch lifecycle {
	case dockerTypes.LifecycleStopped:
		observed = entity.ModelPowerSleeping
	case dockerTypes.LifecycleStarting:
		observed = entity.ModelPowerWaking
	case dockerTypes.LifecycleRunning:
		observed = entity.ModelPowerRunning
	case dockerTypes.LifecycleStopping:
		return entity.ModelPowerIdleStopping
	default: // paused, degraded, unknown
		return entity.ModelPowerUnavailable
	}
	switch session {
	case entity.ModelPowerWaking, entity.ModelPowerUnavailable:
		return session
	case entity.ModelPowerIdleStopping:
		if observed != entity.ModelPowerSleeping {
			return session
		}
	}
	return observed
}

// PowerOf implements ModelPowerReader from memory: no Docker or database call.
func (service *ModelWakeService) PowerOf(containerID string, lifecycle dockerTypes.Lifecycle) entity.ModelPower {
	service.mu.Lock()
	defer service.mu.Unlock()
	if session := service.sessions[containerID]; session != nil && !service.released[containerID] {
		return modelPowerFrom(lifecycle, session.State)
	}
	return modelPowerFrom(lifecycle, "")
}

// move is the only writer of a session's state. It checks the transition
// table, changes the state in memory first (so Begin and Wake see it at once),
// then in the store, and takes the change back when the store refuses it. The
// GPU reservation and, for a move to sleeping, the old state stay until the
// store has confirmed.
// ready, when set, is a last condition checked in the same locked step.
func (service *ModelWakeService) move(ctx context.Context, session *wakeSession, to entity.ModelPower, reason string, ready func() bool) bool {
	service.mu.Lock()
	from := session.State
	current := service.sessions[session.ContainerID]
	known := current == session || current == nil && from == entity.ModelPowerSleeping
	if !known || session.moving || !from.CanTransitionTo(to) || ready != nil && !ready() {
		service.mu.Unlock()
		return false
	}
	before := session.ModelPowerSession
	at := service.now()
	next := before
	next.State, next.StateSince = to, at
	if to != entity.ModelPowerWaking {
		next.ReservedMiB = 0
	}
	if from == entity.ModelPowerWaking && to == entity.ModelPowerRunning {
		next.LastUsedAt = at // the idle clock starts when the model answers
	}
	if to != entity.ModelPowerSleeping {
		session.State, session.StateSince = to, at
	}
	session.moving = true
	service.sessions[session.ContainerID] = session
	service.mu.Unlock()

	stored, err := true, error(nil)
	if service.Store != nil {
		storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), modelPowerStoreTimeout)
		stored, err = service.Store.MoveModelPowerSession(storeCtx, from, next)
		cancel()
	}

	service.mu.Lock()
	session.moving = false
	if err != nil || !stored {
		session.State, session.StateSince = before.State, before.StateSince
		if from == entity.ModelPowerSleeping {
			delete(service.sessions, session.ContainerID)
		}
		service.mu.Unlock()
		log.Printf("[model-power] transition refused model=%s container=%.12s from=%s to=%s reason=%q lost=%t err=%v",
			next.ModelName, next.ContainerID, from, to, reason, err == nil, err)
		if err == nil {
			// Another writer moved the stored session: take its state over.
			if loadErr := service.reload(ctx, session.ContainerID); loadErr != nil {
				log.Printf("[model-power] reload of %.12s failed: %v", next.ContainerID, loadErr)
			}
		}
		return false
	}
	if from == entity.ModelPowerWaking {
		// The model's memory shows in the GPU samples from now on, not in older
		// ones: hold it back until a newer sample.
		session.heldMiB, session.heldSince = before.ReservedMiB, at
	}
	session.ReservedMiB = next.ReservedMiB
	if next.LastUsedAt.After(session.LastUsedAt) {
		session.LastUsedAt = next.LastUsedAt
	}
	if to == entity.ModelPowerSleeping {
		session.State, session.StateSince = to, at
		delete(service.sessions, session.ContainerID)
		delete(service.released, session.ContainerID)
	}
	key := string(from) + "->" + string(to)
	if service.transitions == nil {
		service.transitions = map[string]int{}
	}
	service.transitions[key]++
	count := service.transitions[key]
	service.mu.Unlock()
	log.Printf("[model-power] transition model=%s container=%.12s tenant=%s from=%s to=%s after=%s reason=%q count=%d",
		next.ModelName, next.ContainerID, next.TenantID, from, to, at.Sub(before.StateSince).Round(time.Second), reason, count)
	return true
}

// reload takes over the stored session of one container. It leaves a session
// that another step is changing alone.
func (service *ModelWakeService) reload(ctx context.Context, containerID string) error {
	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), modelPowerStoreTimeout)
	defer cancel()
	stored, err := service.Store.LoadModelPowerSessions(loadCtx)
	if err != nil {
		return err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	session := service.sessions[containerID]
	if session != nil && (session.moving || session.starting) {
		return nil
	}
	for _, row := range stored {
		if row.ContainerID != containerID {
			continue
		}
		if session == nil {
			service.sessions[containerID] = &wakeSession{ModelPowerSession: row}
			return nil
		}
		if session.LastUsedAt.After(row.LastUsedAt) {
			row.LastUsedAt = session.LastUsedAt
		}
		if row.StartedAt == nil {
			row.StartedAt = session.StartedAt
		}
		session.ModelPowerSession = row
		return nil
	}
	delete(service.sessions, containerID)
	return nil
}

// restore loads the stored sessions once, after a start of api-pacs. Until it
// has succeeded nothing is woken or stopped.
//
// Which running containers auto-sleep stops: exactly those with a stored
// session for the start they still run on. The session is stored before the
// container is started, so a running container without one was not woken from
// the viewer: it is an always-on model (or one an administrator or a dispatch
// started) and is never put to sleep.
func (service *ModelWakeService) restore(ctx context.Context) error {
	service.restoreMu.Lock()
	defer service.restoreMu.Unlock()
	if service.restored {
		return nil
	}
	var stored []entity.ModelPowerSession
	if service.Store != nil {
		loadCtx, cancel := context.WithTimeout(ctx, modelPowerStoreTimeout)
		defer cancel()
		var err error
		if stored, err = service.Store.LoadModelPowerSessions(loadCtx); err != nil {
			return err
		}
	}
	service.mu.Lock()
	if service.sessions == nil {
		service.sessions = map[string]*wakeSession{}
	}
	counts := map[string]int{}
	for _, row := range stored {
		session := &wakeSession{ModelPowerSession: row}
		// Uses admitted before the sessions were known.
		if use := service.uses[row.ContainerID]; use != nil && use.last.After(row.LastUsedAt) {
			session.LastUsedAt, session.touched = use.last, true
		}
		service.sessions[row.ContainerID] = session
		counts[string(row.State)]++
	}
	for id, use := range service.uses {
		if use.active == 0 {
			delete(service.uses, id)
		}
	}
	service.sessionsKnown = true
	service.mu.Unlock()
	service.restored = true
	if len(stored) > 0 {
		log.Printf("[model-power] restored %d wake sessions: %s", len(stored), formatCounts(counts))
	}
	return nil
}

func formatCounts(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	text := ""
	for _, key := range keys {
		text += fmt.Sprintf("%s=%d ", key, counts[key])
	}
	return text
}

// noRuntimeEndpoint: the image predates the runtime endpoint. Any other error
// leaves the state of the model unknown.
func noRuntimeEndpoint(err error) bool {
	var status *dockerinference.LifecycleStatusError
	return errors.As(err, &status) &&
		(status.StatusCode == http.StatusNotFound || status.StatusCode == http.StatusMethodNotAllowed || status.StatusCode == http.StatusNotImplemented)
}

// ModelAnswers is the readiness check of a model being woken: its model-info
// answers and its runtime can take a request. An image without the runtime
// endpoint is ready when model-info answers.
func ModelAnswers(api interface {
	GetModelInfo(ctx context.Context, containerName string) (dockerInferenceTypes.GetModelInfoResponse, error)
	GetModelRuntime(ctx context.Context, containerName string) (dockerInferenceTypes.ModelRuntime, error)
}) func(ctx context.Context, containerName string) bool {
	return func(ctx context.Context, containerName string) bool {
		info, err := api.GetModelInfo(ctx, containerName)
		if err != nil || !info.Success {
			return false
		}
		runtime, err := api.GetModelRuntime(ctx, containerName)
		if err != nil {
			return noRuntimeEndpoint(err)
		}
		switch runtime.State {
		case dockerInferenceTypes.RuntimeReady, dockerInferenceTypes.RuntimeUnloaded, dockerInferenceTypes.RuntimeBusy:
			return true
		}
		return false
	}
}

// ModelActivity is what the model itself says about its use. It covers callers
// that do not go through api-pacs.
type ModelActivity struct {
	// Predicting: a request runs now.
	Predicting bool
	// Changing: the weights are being loaded or evicted.
	Changing   bool
	LastUsedAt time.Time
}

// ModelRuntimeActivity asks the model's runtime. An image without the runtime
// endpoint reports nothing.
func ModelRuntimeActivity(api interface {
	GetModelRuntime(ctx context.Context, containerName string) (dockerInferenceTypes.ModelRuntime, error)
}) func(ctx context.Context, containerName string) (ModelActivity, error) {
	return func(ctx context.Context, containerName string) (ModelActivity, error) {
		runtime, err := api.GetModelRuntime(ctx, containerName)
		if noRuntimeEndpoint(err) {
			return ModelActivity{}, nil
		}
		if err != nil {
			return ModelActivity{}, err
		}
		activity := ModelActivity{
			Predicting: runtime.ActiveRequests > 0 || runtime.State == dockerInferenceTypes.RuntimeBusy,
			Changing:   runtime.State == dockerInferenceTypes.RuntimeLoading || runtime.State == dockerInferenceTypes.RuntimeEvicting,
		}
		if runtime.LastUsedAt != nil {
			activity.LastUsedAt = *runtime.LastUsedAt
		}
		return activity, nil
	}
}

// staleRunAge is how long an unfinished execution nobody updates still counts
// as using its model. A prediction that really runs longer is seen by the
// model's runtime.
const staleRunAge = 24 * time.Hour

// ModelRuns reports whether an execution of the session's model is waiting or
// running, under any name the registration gives the model.
func ModelRuns(runs interface {
	HasActiveModelRun(ctx context.Context, tenantID, containerID string, names []string, since time.Time) (bool, error)
}, models interface {
	SelectInferenceModelByID(ctx context.Context, ID string) (entity.InferenceModel, error)
}) func(ctx context.Context, session entity.ModelPowerSession) (bool, error) {
	return func(ctx context.Context, session entity.ModelPowerSession) (bool, error) {
		names := []string{session.ModelName}
		model, err := models.SelectInferenceModelByID(ctx, session.RegistrationID)
		if err != nil && err.Error() != apiError.MissingRecord {
			return false, err
		}
		if model.Name != "" {
			names = append(names, model.Name)
		}
		if model.Deployment != nil && model.Deployment.ModelName != "" {
			names = append(names, model.Deployment.ModelName)
		}
		return runs.HasActiveModelRun(ctx, session.TenantID, session.ContainerID, names, time.Now().Add(-staleRunAge))
	}
}
