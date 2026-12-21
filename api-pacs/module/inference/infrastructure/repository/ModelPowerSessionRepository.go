package repository

import (
	"context"
	"database/sql"
	"errors"

	"api-pacs/module/inference/domain/entity"
)

// ModelPowerSessionDB is the context-aware part of *sqlx.DB the store uses.
type ModelPowerSessionDB interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
	SelectContext(ctx context.Context, dest interface{}, query string, args ...interface{}) error
}

// ModelPowerSessionRepository persists wake sessions in Postgres (table
// model_power_sessions, migration 000028). Every write names the state it
// expects; no row changed means another writer moved the session first.
type ModelPowerSessionRepository struct {
	DB ModelPowerSessionDB
}

var errModelPowerSessionsNotConfigured = errors.New("model power session storage is not configured")

const selectModelPowerSessions = `
	SELECT container_id, tenant_id, registration_id, model_name, gpu_uuid, reserved_mib,
	       state, state_since, woken_by, woken_at, last_used_at
	FROM model_power_sessions`

const claimModelPowerSession = `
	INSERT INTO model_power_sessions
		(container_id, tenant_id, registration_id, model_name, gpu_uuid, reserved_mib,
		 state, state_since, woken_by, woken_at, last_used_at)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	ON CONFLICT (container_id) DO NOTHING`

const moveModelPowerSession = `
	UPDATE model_power_sessions
	SET state = $3, state_since = $4, reserved_mib = $5, last_used_at = $6
	WHERE container_id = $1 AND state = $2`

const endModelPowerSession = `DELETE FROM model_power_sessions WHERE container_id = $1 AND state = $2`

const touchModelPowerSession = `
	UPDATE model_power_sessions SET last_used_at = GREATEST(last_used_at, $2) WHERE container_id = $1`

// LoadModelPowerSessions returns every open session.
func (repository *ModelPowerSessionRepository) LoadModelPowerSessions(ctx context.Context) ([]entity.ModelPowerSession, error) {
	if repository.DB == nil {
		return nil, errModelPowerSessionsNotConfigured
	}
	sessions := []entity.ModelPowerSession{}
	if err := repository.DB.SelectContext(ctx, &sessions, selectModelPowerSessions); err != nil {
		return nil, err
	}
	return sessions, nil
}

// MoveModelPowerSession stores session's state for the row still in state
// from. Leaving "sleeping" opens the session and entering it ends the session.
// It reports false when the row was not in state from.
func (repository *ModelPowerSessionRepository) MoveModelPowerSession(ctx context.Context, from entity.ModelPower, session entity.ModelPowerSession) (bool, error) {
	if repository.DB == nil {
		return false, errModelPowerSessionsNotConfigured
	}
	if !from.CanTransitionTo(session.State) {
		return false, nil
	}
	var result sql.Result
	var err error
	switch {
	case from == entity.ModelPowerSleeping:
		result, err = repository.DB.ExecContext(ctx, claimModelPowerSession, session.ContainerID, session.TenantID,
			session.RegistrationID, session.ModelName, session.GPUUUID, session.ReservedMiB, string(session.State),
			session.StateSince, session.WokenBy, session.WokenAt, session.LastUsedAt)
	case session.State == entity.ModelPowerSleeping:
		result, err = repository.DB.ExecContext(ctx, endModelPowerSession, session.ContainerID, string(from))
	default:
		result, err = repository.DB.ExecContext(ctx, moveModelPowerSession, session.ContainerID, string(from),
			string(session.State), session.StateSince, session.ReservedMiB, session.LastUsedAt)
	}
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// TouchModelPowerSession stores the last use of a woken model.
func (repository *ModelPowerSessionRepository) TouchModelPowerSession(ctx context.Context, session entity.ModelPowerSession) error {
	if repository.DB == nil {
		return errModelPowerSessionsNotConfigured
	}
	_, err := repository.DB.ExecContext(ctx, touchModelPowerSession, session.ContainerID, session.LastUsedAt)
	return err
}
