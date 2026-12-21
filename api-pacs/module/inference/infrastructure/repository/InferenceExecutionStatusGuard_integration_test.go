package repository

import (
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
)

const executionStatusGuardMigration = "../../../../infrastructures/database/postgresql/migrations/000025_execution_status_guard"

// executionGuardTx opens a transaction on a migrated database that is rolled
// back at the end. All identifiers are synthetic.
func executionGuardTx(t *testing.T) *sqlx.Tx {
	t.Helper()
	databaseURL := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	database, err := sqlx.Connect("pgx", databaseURL)
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	tx, err := database.Beginx()
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	tx.MustExec(`
		INSERT INTO ingestion_jobs (
			id, tenant_id, dicom_modality, container_id, model_id, model_name,
			model_version, modalities, stability_minutes, recent_window_minutes,
			missing_polls_threshold, schedule_start_timestamp, schedule_end_timestamp, status
		) VALUES ('guard-job', 'guard-tenant', 'XA', 'container', 'model', 'model', 'v1',
			ARRAY['XA'], 1, 60, 3, now(), now(), 'RUNNING')`)
	tx.MustExec(`
		INSERT INTO ingestion_candidates (
			id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status
		) VALUES ('guard-cand', 'guard-tenant', 'guard-job', '8.1', now(), now(), now(), 'RETRIEVED')`)
	return tx
}

func insertGuardRun(t *testing.T, tx *sqlx.Tx, id, study string, number int, trigger, phase string, outcome, completedAt interface{}) {
	t.Helper()
	_, err := tx.Exec(`
		INSERT INTO ingestion_processing_runs (
			id, tenant_id, study_instance_uid, run_number, run_trigger, phase, outcome, completed_at
		) VALUES ($1, 'guard-tenant', $2, $3, $4, $5, $6, $7)`, id, study, number, trigger, phase, outcome, completedAt)
	require.NoError(t, err)
}

func insertGuardExecution(tx *sqlx.Tx, id string, runID interface{}, status string, completedAt interface{}) error {
	_, err := tx.Exec(`
		INSERT INTO ingestion_processing_jobs (
			id, processing_run_id, candidate_id, tenant_id, model_name, status, completed_at
		) VALUES ($1::text, $2, 'guard-cand', 'guard-tenant', 'model ' || $1::text, $3, $4)`, id, runID, status, completedAt)
	return err
}

// The database refuses exactly the status changes the domain refuses.
func TestExecutionStatusGuardMatchesTheTransitionTable(t *testing.T) {
	tx := executionGuardTx(t)
	insertGuardRun(t, tx, "guard-run", "8.1", 1, "AUTO", "QUEUED", nil, nil)

	for fromIndex, from := range allExecutionStatuses {
		for toIndex, to := range allExecutionStatuses {
			id := fmt.Sprintf("guard-%d-%d", fromIndex, toIndex)
			require.NoError(t, insertGuardExecution(tx, id, "guard-run", string(from), nil))

			tx.MustExec(`SAVEPOINT attempt`)
			var completedAt *time.Time
			err := tx.Get(&completedAt, `
				UPDATE ingestion_processing_jobs SET status = $1 WHERE id = $2 RETURNING completed_at`, to, id)
			if !from.CanTransitionTo(to) {
				require.ErrorContains(t, err, fmt.Sprintf("cannot go from %s to %s", from, to))
				require.ErrorContains(t, err, "23514", "a check violation")
				tx.MustExec(`ROLLBACK TO SAVEPOINT attempt`)
				continue
			}
			require.NoError(t, err, "%s to %s", from, to)
			require.Equal(t, to.IsTerminal(), completedAt != nil, "%s to %s: completed_at", from, to)
		}
	}

	// A finished execution cannot lose its completion time.
	require.NoError(t, insertGuardExecution(tx, "guard-done", "guard-run", "completed", time.Now()))
	for _, statement := range []string{
		`UPDATE ingestion_processing_jobs SET completed_at = NULL WHERE id = 'guard-done'`,
		`UPDATE ingestion_processing_jobs SET status = 'completed', completed_at = NULL WHERE id = 'guard-done'`,
	} {
		tx.MustExec(`SAVEPOINT attempt`)
		_, err := tx.Exec(statement)
		require.ErrorContains(t, err, "ck_ingestion_processing_jobs_terminal_completed_at")
		tx.MustExec(`ROLLBACK TO SAVEPOINT attempt`)
	}
}

// The migration repairs what earlier releases left behind, and can be taken
// back and applied again.
func TestExecutionStatusGuardMigrationRepairsExistingRows(t *testing.T) {
	tx := executionGuardTx(t)
	migrate := func(direction string) {
		t.Helper()
		script, err := os.ReadFile(executionStatusGuardMigration + "." + direction + ".sql")
		require.NoError(t, err)
		// The test rolls everything back, so it keeps its own transaction.
		statements := regexp.MustCompile(`(?m)^(BEGIN|COMMIT);$`).ReplaceAllString(string(script), "")
		_, err = tx.Exec(statements)
		require.NoError(t, err, direction)
	}
	migrate("down")

	completed := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	// A dispatch failure without a completion time, in a run without one.
	insertGuardRun(t, tx, "guard-dispatch", "8.2", 1, "AUTO", "TERMINAL", "FAILED", nil)
	require.NoError(t, insertGuardExecution(tx, "guard-dispatch-x", "guard-dispatch", "failed", nil))
	// The race: the result arrived, then the dispatch wrote queued over it.
	insertGuardRun(t, tx, "guard-success", "8.3", 1, "AUTO", "TERMINAL", "SUCCESS", completed)
	require.NoError(t, insertGuardExecution(tx, "guard-success-x", "guard-success", "queued", completed))
	insertGuardRun(t, tx, "guard-noresult", "8.4", 1, "AUTO", "TERMINAL", "NO_RESULT", completed)
	require.NoError(t, insertGuardExecution(tx, "guard-noresult-x", "guard-noresult", "queued", completed))
	insertGuardRun(t, tx, "guard-unknown", "8.5", 1, "AUTO", "TERMINAL", "FAILED", completed)
	require.NoError(t, insertGuardExecution(tx, "guard-unknown-x", "guard-unknown", "queued", nil))
	insertGuardRun(t, tx, "guard-replaced", "8.6", 1, "AUTO", "TERMINAL", "FAILED", completed)
	require.NoError(t, insertGuardExecution(tx, "guard-replaced-x", "guard-replaced", "queued", nil))
	insertGuardRun(t, tx, "guard-replacement", "8.6", 2, "MANUAL_REPROCESS", "QUEUED", nil, nil)
	require.NoError(t, insertGuardExecution(tx, "guard-replacement-x", "guard-replacement", "queued", nil))
	insertGuardRun(t, tx, "guard-viewer", "8.6", 3, "VIEWER_REQUEST", "TERMINAL", "FAILED", completed)
	require.NoError(t, insertGuardExecution(tx, "guard-viewer-x", "guard-viewer", "running", nil))

	// A viewer run whose model was started again since is not opened again.
	insertGuardRun(t, tx, "guard-viewer-old", "8.7", 1, "VIEWER_REQUEST", "TERMINAL", "FAILED", completed)
	require.NoError(t, insertGuardExecution(tx, "guard-viewer-old-x", "guard-viewer-old", "queued", nil))
	insertGuardRun(t, tx, "guard-viewer-new", "8.7", 2, "VIEWER_REQUEST", "QUEUED", nil, nil)
	require.NoError(t, insertGuardExecution(tx, "guard-viewer-new-x", "guard-viewer-new", "queued", nil))
	tx.MustExec(`UPDATE ingestion_processing_jobs SET model_name = 'same model' WHERE id IN ('guard-viewer-old-x', 'guard-viewer-new-x')`)

	check := func(when string) {
		t.Helper()
		for id, want := range map[string]string{
			"guard-dispatch":    "TERMINAL/FAILED/failed",
			"guard-success":     "TERMINAL/SUCCESS/completed",
			"guard-noresult":    "TERMINAL/NO_RESULT/skipped",
			"guard-unknown":     "QUEUED/-/queued",
			"guard-replaced":    "TERMINAL/FAILED/failed",
			"guard-replacement": "QUEUED/-/queued",
			"guard-viewer":      "PROCESSING/-/running",
			"guard-viewer-old":  "TERMINAL/FAILED/failed",
			"guard-viewer-new":  "QUEUED/-/queued",
		} {
			var got string
			require.NoError(t, tx.Get(&got, `
				SELECT runs.phase || '/' || COALESCE(runs.outcome::text, '-') || '/' || jobs.status
				FROM ingestion_processing_runs runs JOIN ingestion_processing_jobs jobs ON jobs.processing_run_id = runs.id
				WHERE runs.id = $1`, id))
			require.Equal(t, want, got, "%s: %s", when, id)
		}
		var illegal int
		require.NoError(t, tx.Get(&illegal, `
			SELECT COUNT(*) FROM ingestion_processing_runs runs
			JOIN ingestion_processing_jobs jobs ON jobs.processing_run_id = runs.id
			WHERE runs.tenant_id = 'guard-tenant' AND (
				(runs.phase = 'TERMINAL') <> (runs.completed_at IS NOT NULL)
				OR (jobs.status IN ('completed', 'failed', 'skipped', 'cancelled') AND jobs.completed_at IS NULL)
				OR (runs.phase = 'TERMINAL' AND jobs.status IN ('pending', 'queued', 'running')))`))
		require.Zero(t, illegal, when)
	}
	migrate("up")
	check("up")
	migrate("down")
	migrate("up")
	check("down and up again")
}

// The migration runs while the gateway works: a transaction that holds a run
// and then writes its execution, and one that creates a run of the study.
func TestExecutionStatusGuardMigrationWaitsForLiveTransactions(t *testing.T) {
	databaseURL := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	script, err := os.ReadFile(executionStatusGuardMigration + ".up.sql")
	require.NoError(t, err)
	const study = "8.9"
	for name, test := range map[string]struct {
		outcome string
		first   string
		second  string
		want    string
	}{
		"callback": {
			"SUCCESS", `SELECT id FROM ingestion_processing_runs WHERE id = 'guard-live' FOR UPDATE`,
			`UPDATE ingestion_processing_jobs SET modality = 'XA' WHERE id = 'guard-live-x'`, "completed",
		},
		"new run": {
			"FAILED", `SELECT pg_advisory_xact_lock(hashtextextended('` + processingRunStudyLockKey("guard-live-tenant", study) + `', 0))`,
			`INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
			 VALUES ('guard-live-2', 'guard-live-tenant', '` + study + `', 2, 'AUTO', 'QUEUED')`, "failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			database, err := sqlx.Connect("pgx", databaseURL)
			require.NoError(t, err)
			defer database.Close()
			cleanup := func() {
				for _, table := range []string{"ingestion_jobs", "ingestion_processing_runs"} {
					_, _ = database.Exec(`DELETE FROM ` + table + ` WHERE tenant_id = 'guard-live-tenant'`)
				}
			}
			cleanup()
			defer cleanup()
			database.MustExec(`
				INSERT INTO ingestion_jobs (
					id, tenant_id, dicom_modality, container_id, model_id, model_name,
					model_version, modalities, stability_minutes, recent_window_minutes,
					missing_polls_threshold, schedule_start_timestamp, schedule_end_timestamp, status
				) VALUES ('guard-live', 'guard-live-tenant', 'XA', 'container', 'model', 'model', 'v1',
					ARRAY['XA'], 1, 60, 3, now(), now(), 'RUNNING')`)
			database.MustExec(`
				INSERT INTO ingestion_candidates (
					id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status
				) VALUES ('guard-live', 'guard-live-tenant', 'guard-live', $1, now(), now(), now(), 'RETRIEVED')`, study)
			database.MustExec(`
				INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase, outcome)
				VALUES ('guard-live', 'guard-live-tenant', $1, 1, 'AUTO', 'TERMINAL', $2)`, study, test.outcome)
			database.MustExec(`
				INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status)
				VALUES ('guard-live-x', 'guard-live', 'guard-live', 'guard-live-tenant', 'model', 'queued')`)

			live, err := database.Beginx()
			require.NoError(t, err)
			defer live.Rollback()
			live.MustExec(test.first)
			if name == "new run" {
				live.MustExec(test.second)
			}
			migrated := make(chan error, 1)
			go func() {
				_, migrateErr := database.Exec(string(script))
				migrated <- migrateErr
			}()
			require.Eventually(t, func() bool {
				var waiting bool
				return database.Get(&waiting, `SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE wait_event_type = 'Lock' AND query LIKE '-- The status of a model execution%'
					  AND pid <> pg_backend_pid())`) == nil && waiting
			}, 4*time.Second, 5*time.Millisecond, "the migration waits")
			if name == "callback" {
				_, err = live.Exec(test.second)
				require.NoError(t, err, "the live transaction is not a deadlock victim")
			}
			require.NoError(t, live.Commit())
			require.NoError(t, <-migrated)
			var status string
			require.NoError(t, database.Get(&status, `SELECT status FROM ingestion_processing_jobs WHERE id = 'guard-live-x'`))
			require.Equal(t, test.want, status)
		})
	}
}
