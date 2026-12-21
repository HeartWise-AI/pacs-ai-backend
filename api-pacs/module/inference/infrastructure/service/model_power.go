package service

import (
	"context"
	"fmt"
	"log"
	"sort"
	"time"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	"api-pacs/module/inference/domain/entity"
)

// ModelPowerStore keeps wake sessions across api-pacs restarts.
type ModelPowerStore interface {
	LoadModelPowerSessions(ctx context.Context) ([]entity.ModelPowerSession, error)
	// MoveModelPowerSession stores session.State if the stored session is still
	// in state from (no stored session = sleeping); false when it is not.
	MoveModelPowerSession(ctx context.Context, from entity.ModelPower, session entity.ModelPowerSession) (bool, error)
	TouchModelPowerSession(ctx context.Context, session entity.ModelPowerSession) error
}

// ModelPowerReader answers the power state of an already inspected container.
type ModelPowerReader interface {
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
	if session := service.sessions[containerID]; session != nil {
		return modelPowerFrom(lifecycle, session.State)
	}
	return modelPowerFrom(lifecycle, "")
}

// move is the only writer of a session's state. It checks the transition
// table, changes the state in memory first (so Begin and Wake see it at once),
// then in the store, and takes the change back when the store refuses it.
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
	session.State, session.StateSince = to, at
	if to != entity.ModelPowerWaking {
		session.ReservedMiB = 0
	}
	if from == entity.ModelPowerWaking && to == entity.ModelPowerRunning {
		session.LastUsedAt = at // the idle clock starts when the model answers
	}
	session.moving = true
	service.sessions[session.ContainerID] = session
	next := session.ModelPowerSession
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
		session.State, session.StateSince, session.ReservedMiB = before.State, before.StateSince, before.ReservedMiB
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
	if to == entity.ModelPowerSleeping {
		delete(service.sessions, session.ContainerID)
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

// reload replaces the session of one container by its stored one.
func (service *ModelWakeService) reload(ctx context.Context, containerID string) error {
	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), modelPowerStoreTimeout)
	defer cancel()
	stored, err := service.Store.LoadModelPowerSessions(loadCtx)
	if err != nil {
		return err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	active := 0
	if old := service.sessions[containerID]; old != nil {
		active = old.active
	}
	delete(service.sessions, containerID)
	for _, session := range stored {
		if session.ContainerID == containerID {
			service.sessions[containerID] = &wakeSession{ModelPowerSession: session, active: active}
		}
	}
	return nil
}

// restore loads the stored sessions once, after a start of api-pacs. Until it
// has succeeded nothing is woken or stopped.
//
// Which running containers auto-sleep adopts: exactly those with a stored
// session. The session is stored before the container is started, so a running
// container without one was not woken from the viewer: it is an always-on model
// (or one an administrator or a dispatch started) and is never put to sleep.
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
	for _, session := range stored {
		service.sessions[session.ContainerID] = &wakeSession{ModelPowerSession: session}
		counts[string(session.State)]++
	}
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

// ModelAnswers is the readiness check of a model being woken: its model-info
// answers and its runtime does not say it is still loading its weights. An
// image without the runtime endpoint is ready when model-info answers.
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
		return err != nil || runtime.State != dockerInferenceTypes.RuntimeLoading
	}
}
