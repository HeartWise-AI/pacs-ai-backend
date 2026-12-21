package repository

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"api-pacs/module/inference/domain/entity"
)

func powerSession(id string, state entity.ModelPower, reserved int, at time.Time) entity.ModelPowerSession {
	return entity.ModelPowerSession{
		ContainerID: id, TenantID: "t1", RegistrationID: "m1", ModelName: "med-gemma", GPUUUID: "GPU-x", ReservedMiB: reserved,
		State: state, StateSince: at, WokenBy: "u1", WokenAt: at, LastUsedAt: at,
	}
}

func TestModelPowerSessionRepositoryRefusesIllegalMovesWithoutAQuery(t *testing.T) {
	database, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	repository := &ModelPowerSessionRepository{DB: sqlx.NewDb(database, "sqlmock")}
	for _, from := range entity.ModelPowers {
		for _, to := range entity.ModelPowers {
			if from.CanTransitionTo(to) {
				mock.ExpectExec("model_power_sessions").WillReturnResult(sqlmock.NewResult(0, 1))
			}
			moved, err := repository.MoveModelPowerSession(context.Background(), from, powerSession("c", to, 0, time.Now()))
			require.NoError(t, err)
			require.Equal(t, from.CanTransitionTo(to), moved, "%s -> %s", from, to)
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())

	_, err = (&ModelPowerSessionRepository{}).LoadModelPowerSessions(context.Background())
	require.Error(t, err)
}

// Runs against a scratch Postgres that has migration 000028 applied:
// TEST_POSTGRES_URL=postgres://... go test ./module/inference/infrastructure/repository/ -run ModelPower
func TestModelPowerSessionRepositoryAgainstPostgreSQL(t *testing.T) {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL not set")
	}
	db, err := sqlx.Connect("postgres", url)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(`DELETE FROM model_power_sessions`)
	require.NoError(t, err)
	repository := &ModelPowerSessionRepository{DB: db}
	ctx := context.Background()
	at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	// Every (from, to) pair, from a row really in state from.
	for _, from := range entity.ModelPowers {
		for _, to := range entity.ModelPowers {
			_, err = db.Exec(`DELETE FROM model_power_sessions`)
			require.NoError(t, err)
			reserved := func(state entity.ModelPower) int {
				if state == entity.ModelPowerWaking {
					return 9712
				}
				return 0
			}
			if from != entity.ModelPowerSleeping {
				_, err = db.NamedExec(`INSERT INTO model_power_sessions (container_id, tenant_id, registration_id, model_name, gpu_uuid, reserved_mib, state, state_since, woken_by, woken_at, last_used_at)
					VALUES (:container_id, :tenant_id, :registration_id, :model_name, :gpu_uuid, :reserved_mib, :state, :state_since, :woken_by, :woken_at, :last_used_at)`,
					powerSession("c", from, reserved(from), at))
				require.NoError(t, err)
			}
			moved, err := repository.MoveModelPowerSession(ctx, from, powerSession("c", to, reserved(to), at.Add(time.Minute)))
			require.NoError(t, err)
			require.Equal(t, from.CanTransitionTo(to), moved, "%s -> %s", from, to)
			want := from
			if moved {
				want = to
			}
			sessions, err := repository.LoadModelPowerSessions(ctx)
			require.NoError(t, err)
			if want == entity.ModelPowerSleeping {
				require.Empty(t, sessions)
				continue
			}
			require.Len(t, sessions, 1)
			require.Equal(t, want, sessions[0].State)
		}
	}

	// A stale writer and a second claim change nothing.
	_, err = db.Exec(`DELETE FROM model_power_sessions`)
	require.NoError(t, err)
	waking := powerSession("c", entity.ModelPowerWaking, 9712, at)
	for _, want := range []bool{true, false} {
		moved, err := repository.MoveModelPowerSession(ctx, entity.ModelPowerSleeping, waking)
		require.NoError(t, err)
		require.Equal(t, want, moved)
	}
	moved, err := repository.MoveModelPowerSession(ctx, entity.ModelPowerRunning, powerSession("c", entity.ModelPowerIdleStopping, 0, at))
	require.NoError(t, err)
	require.False(t, moved)

	// The database refuses what the table does not describe.
	for _, statement := range []string{
		`UPDATE model_power_sessions SET state = 'sleeping', reserved_mib = 0`,
		`UPDATE model_power_sessions SET state = 'running'`,
		`UPDATE model_power_sessions SET reserved_mib = 0`,
	} {
		_, err = db.Exec(statement)
		require.Error(t, err, statement)
	}

	// The last use never goes back.
	used := waking
	used.LastUsedAt = at.Add(time.Hour)
	require.NoError(t, repository.TouchModelPowerSession(ctx, used))
	require.NoError(t, repository.TouchModelPowerSession(ctx, waking))
	sessions, err := repository.LoadModelPowerSessions(ctx)
	require.NoError(t, err)
	require.True(t, sessions[0].LastUsedAt.Equal(at.Add(time.Hour)))
	require.Equal(t, "u1", sessions[0].WokenBy)
}
