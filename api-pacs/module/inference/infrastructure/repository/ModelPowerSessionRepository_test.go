package repository

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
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

	// The container start is kept to the microsecond and survives writes
	// without one.
	require.Nil(t, sessions[0].StartedAt)
	started := at.Add(1234567 * time.Microsecond)
	used.StartedAt = &started
	require.NoError(t, repository.TouchModelPowerSession(ctx, used))
	moved, err = repository.MoveModelPowerSession(ctx, entity.ModelPowerWaking, powerSession("c", entity.ModelPowerRunning, 0, at))
	require.NoError(t, err)
	require.True(t, moved)
	sessions, err = repository.LoadModelPowerSessions(ctx)
	require.NoError(t, err)
	require.True(t, sessions[0].StartedAt.Equal(started))

	// Adoption opens a running session once.
	adopted := powerSession("d", entity.ModelPowerRunning, 0, at)
	adopted.StartedAt = &started
	for _, want := range []bool{true, false} {
		opened, err := repository.MoveModelPowerSession(ctx, entity.ModelPowerSleeping, adopted)
		require.NoError(t, err)
		require.Equal(t, want, opened)
	}
}

// Same database; also needs migrations 000001 to 000009.
func TestHasActiveModelRunAgainstPostgreSQL(t *testing.T) {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL not set")
	}
	db, err := sqlx.Connect("postgres", url)
	require.NoError(t, err)
	defer db.Close()
	tx, err := db.Beginx()
	require.NoError(t, err)
	defer tx.Rollback()
	// Only these tables' own columns matter here.
	_, err = tx.Exec(`SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO ingestion_jobs (id, tenant_id, dicom_modality, container_id, model_id, model_name, model_version, modalities, schedule_start_timestamp, schedule_end_timestamp, status)
		VALUES ('mp-job', 't1', 'DX', 'container-a', 'registration', 'Job-Name', '1', '{DX}', now(), now(), 'STOPPED')`)
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO ingestion_candidates (id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status)
		VALUES ('mp-c', 't1', 'mp-job', '1.2.3', now(), now(), now(), 'RETRIEVED')`)
	require.NoError(t, err)
	repository := &ModelPowerSessionRepository{DB: tx}
	ctx := context.Background()
	active := func(container string, registrations ...entity.InferenceModel) bool {
		found, err := repository.HasActiveModelRun(ctx, container, registrations, time.Now().Add(-24*time.Hour))
		require.NoError(t, err)
		return found
	}
	registered := func(tenant, id, artifact string) entity.InferenceModel {
		return entity.InferenceModel{ID: id, TenantID: tenant, Deployment: &entity.InferenceModelDeployment{ArtifactModelID: artifact}}
	}
	for _, status := range []string{"pending", "queued", "running", "completed", "failed", "skipped", "cancelled"} {
		_, err = tx.Exec(`DELETE FROM ingestion_processing_jobs`)
		require.NoError(t, err)
		_, err = tx.Exec(`INSERT INTO ingestion_processing_jobs (id, candidate_id, tenant_id, model_name, status, completed_at)
			VALUES ('mp-1', 'mp-c', 't1', 'Job-Name', CAST($1 AS inference_ingestion_processing_job_status),
				CASE WHEN $1 IN ('completed', 'failed', 'skipped', 'cancelled') THEN now() END)`, status)
		require.NoError(t, err)
		want := status == "pending" || status == "queued" || status == "running"
		require.Equal(t, want, active("container-a"), "%s by the container of its job, any tenant", status)
		require.Equal(t, want, active("container-a", registered("t2", "other", "")), status)
		require.Equal(t, want, active("container-b", registered("t2", "other", ""), registered("t1", "registration", "")), "%s: the container was replaced", status)
		require.Equal(t, want, active("container-b", registered("t1", "new", "registration")), "%s by the model ID of the artifact", status)
		require.False(t, active("container-b"))
		require.False(t, active("container-b", registered("t2", "registration", "")), "another tenant's model with that ID")
	}
	_, err = tx.Exec(`UPDATE ingestion_processing_jobs SET status = 'running', completed_at = NULL, updated_at = now() - interval '25 hours'`)
	require.NoError(t, err)
	require.False(t, active("container-a"), "abandoned")
	// Among many finished executions the query reads the unfinished ones only.
	_, err = tx.Exec(`INSERT INTO ingestion_processing_jobs (id, candidate_id, tenant_id, model_name, status, completed_at)
		SELECT 'mp-' || n, 'mp-c' || n, 't1', 'Job-Name', 'completed', now() FROM generate_series(2, 5000) AS n`)
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO ingestion_candidates (id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status)
		SELECT 'mp-c' || n, 't1', 'mp-job', '9.9.' || n, now(), now(), now(), 'RETRIEVED' FROM generate_series(2, 5000) AS n`)
	require.NoError(t, err)
	for _, table := range []string{"ingestion_processing_jobs", "ingestion_candidates"} {
		_, err = tx.Exec(`ANALYZE ` + table)
		require.NoError(t, err)
	}
	var plan []string
	require.NoError(t, tx.Select(&plan, "EXPLAIN "+activeModelRun, "container-a", pq.Array([]string{"t1"}), pq.Array([]string{"m"}), time.Now()))
	text := strings.Join(plan, "\n")
	require.NotContains(t, text, "Seq Scan on ingestion_processing_jobs", text)
	require.NotContains(t, text, "Seq Scan on ingestion_candidates", text)
	t.Log(text)
}
