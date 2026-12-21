package entity

import "time"

// ModelPower is the power state of a registered model's container.
type ModelPower string

const (
	// ModelPowerSleeping: the container is stopped; the viewer can wake it.
	ModelPowerSleeping ModelPower = "sleeping"
	// ModelPowerWaking: the container starts and the model does not answer yet.
	ModelPowerWaking ModelPower = "waking"
	// ModelPowerRunning: the container runs.
	ModelPowerRunning ModelPower = "running"
	// ModelPowerIdleStopping: the container is being stopped.
	ModelPowerIdleStopping ModelPower = "idle_stopping"
	// ModelPowerUnavailable: the start failed or timed out, or the container is
	// in a state nobody can wake it from (paused, dead, unknown).
	ModelPowerUnavailable ModelPower = "unavailable"
)

// ModelPowers lists every state.
var ModelPowers = []ModelPower{
	ModelPowerSleeping, ModelPowerWaking, ModelPowerRunning, ModelPowerIdleStopping, ModelPowerUnavailable,
}

// modelPowerTransitions is the only definition of the legal moves.
var modelPowerTransitions = map[ModelPower][]ModelPower{
	// sleeping -> running: an administrator puts a container that already runs,
	// and so has no session, under auto-sleep.
	ModelPowerSleeping: {ModelPowerWaking, ModelPowerRunning},
	// waking -> sleeping and running -> sleeping: somebody else stopped or
	// started the container, so the wake session ends.
	ModelPowerWaking:  {ModelPowerRunning, ModelPowerUnavailable, ModelPowerSleeping},
	ModelPowerRunning: {ModelPowerIdleStopping, ModelPowerSleeping},
	// idle_stopping -> running: the stop failed or the model is in use after all.
	ModelPowerIdleStopping: {ModelPowerSleeping, ModelPowerRunning},
	ModelPowerUnavailable:  {ModelPowerSleeping},
}

// CanTransitionTo applies the transition table. A move to the same state is
// not a transition.
func (power ModelPower) CanTransitionTo(next ModelPower) bool {
	for _, allowed := range modelPowerTransitions[power] {
		if allowed == next {
			return true
		}
	}
	return false
}

// ModelPowerSession is the wake session of a container api-pacs woke (table
// model_power_sessions, migration 000028). It ends when the model sleeps.
type ModelPowerSession struct {
	ContainerID    string     `db:"container_id"`
	TenantID       string     `db:"tenant_id"`
	RegistrationID string     `db:"registration_id"`
	ModelName      string     `db:"model_name"`
	GPUUUID        string     `db:"gpu_uuid"`
	ReservedMiB    int        `db:"reserved_mib"`
	State          ModelPower `db:"state"`
	StateSince     time.Time  `db:"state_since"`
	WokenBy        string     `db:"woken_by"`
	WokenAt        time.Time  `db:"woken_at"`
	LastUsedAt     time.Time  `db:"last_used_at"`
	// StartedAt is the container start this session covers, as Docker reports
	// it. A container on any other start, or a session without one, is never
	// stopped.
	StartedAt *time.Time `db:"started_at"`
}
