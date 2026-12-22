package repository

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
)

const runOutcomeMigration = "../../../../infrastructures/database/postgresql/migrations/000030_run_outcome"

// migrationSQL returns the part of the migration from one text up to another,
// without its transactions.
func migrationSQL(t *testing.T, direction, from, to string) string {
	t.Helper()
	script := migrationPart(t, direction, from, to)
	return regexp.MustCompile(`(?m)^(BEGIN|COMMIT);$`).ReplaceAllString(script, "")
}

func migrationPart(t *testing.T, direction, from, to string) string {
	t.Helper()
	content, err := os.ReadFile(runOutcomeMigration + "." + direction + ".sql")
	require.NoError(t, err)
	_, script, found := strings.Cut(string(content), from)
	require.True(t, found, from)
	if to != "" {
		script, _, found = strings.Cut(script, to)
		require.True(t, found, to)
	}
	return from + script
}

// The migration gives every finished run the outcome of the Go aggregate and
// every candidate the status of its latest run, and can be taken back and
// applied again.
func TestRunOutcomeMigrationRepairsExistingRows(t *testing.T) {
	tx := executionGuardTx(t)
	migrate := func(direction string) {
		t.Helper()
		// The test rolls everything back, so it keeps its own transaction.
		_, err := tx.Exec(migrationSQL(t, direction, "", ""))
		require.NoError(t, err, direction)
	}
	migrate("down")
	// New writes are held to the rule before the old rows are repaired.
	tx.MustExec(`SAVEPOINT first_step`)
	insertGuardRun(t, tx, "mig-gap", "8.1", 98, "AUTO", "QUEUED", nil, nil)
	_, err := tx.Exec(migrationSQL(t, "up", "", "-- 2. "))
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE ingestion_processing_runs SET phase = 'TERMINAL' WHERE id = 'mig-gap'`)
	require.ErrorContains(t, err, "ck_ingestion_processing_runs_terminal_outcome")
	tx.MustExec(`ROLLBACK TO SAVEPOINT first_step`)

	ended := time.Now().UTC().Add(-time.Hour)
	runs := []struct {
		id, phase  string
		stored     any
		cancelled  bool
		executions []string
		want       any
	}{
		{"mig-null-success", "TERMINAL", nil, false, []string{"completed"}, "SUCCESS"},
		{"mig-null-noresult", "TERMINAL", nil, false, []string{"skipped", "skipped"}, "NO_RESULT"},
		{"mig-null-empty", "TERMINAL", nil, false, nil, "NO_RESULT"},
		{"mig-null-failed", "TERMINAL", nil, false, []string{"cancelled", "cancelled"}, "FAILED"},
		{"mig-null-cancelled", "TERMINAL", nil, true, []string{"cancelled", "skipped"}, "CANCELLED"},
		{"mig-skips", "TERMINAL", "SUCCESS", false, []string{"completed", "skipped"}, "SUCCESS_WITH_SKIPS"},
		{"mig-partial", "TERMINAL", "SUCCESS_WITH_SKIPS", false, []string{"completed", "skipped", "failed"}, "PARTIAL_SUCCESS"},
		{"mig-result-kept", "TERMINAL", "FAILED", true, []string{"completed", "cancelled"}, "PARTIAL_SUCCESS"},
		{"mig-cancelled-kept", "TERMINAL", "CANCELLED", false, []string{"cancelled"}, "CANCELLED"},
		// Its executions were deleted with their candidate: what it ended with is still right.
		{"mig-emptied", "TERMINAL", "SUCCESS", false, nil, "SUCCESS"},
		{"mig-right", "TERMINAL", "FAILED", false, []string{"failed", "skipped"}, "FAILED"},
		{"mig-active", "PROCESSING", "SUCCESS", false, []string{"completed", "running"}, nil},
	}
	for index, test := range runs {
		insertGuardRun(t, tx, test.id, "8.1", index+1, "VIEWER_REQUEST", test.phase, test.stored, ended)
		if test.cancelled {
			tx.MustExec(`UPDATE ingestion_processing_runs SET cancelled_at = $2 WHERE id = $1`, test.id, ended)
		}
		for number, status := range test.executions {
			require.NoError(t, insertGuardExecution(tx, test.id+string(rune('a'+number)), test.id, status, ended))
		}
	}
	// The candidate's latest run (mig-active) is running; its status is stale.
	tx.MustExec(`UPDATE ingestion_candidates SET processing_status = 'completed' WHERE id = 'guard-cand'`)

	migrate("up")
	for _, test := range runs {
		var outcome *string
		var version int
		require.NoError(t, tx.QueryRow(`SELECT outcome, version FROM ingestion_processing_runs WHERE id = $1`, test.id).Scan(&outcome, &version))
		if test.want == nil {
			require.Nil(t, outcome, test.id)
		} else {
			require.NotNil(t, outcome, test.id)
			require.Equal(t, test.want, *outcome, test.id)
		}
		if test.want == test.stored {
			require.Equal(t, 1, version, "%s: a right row is not written", test.id)
		}
	}
	candidateStatus := func() (status string) {
		require.NoError(t, tx.Get(&status, `SELECT processing_status FROM ingestion_candidates WHERE id = 'guard-cand'`))
		return status
	}
	require.Equal(t, "running", candidateStatus())

	for name, statement := range map[string]string{
		"a finished run without an outcome": `UPDATE ingestion_processing_runs SET outcome = NULL WHERE id = 'mig-right'`,
		"an unfinished run with an outcome": `UPDATE ingestion_processing_runs SET outcome = 'FAILED' WHERE id = 'mig-active'`,
		"a new finished run without outcome": `INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
			VALUES ('mig-new', 'guard-tenant', '8.1', 99, 'AUTO', 'TERMINAL')`,
	} {
		tx.MustExec(`SAVEPOINT attempt`)
		_, err := tx.Exec(statement)
		require.ErrorContains(t, err, "ck_ingestion_processing_runs_terminal_outcome", name)
		tx.MustExec(`ROLLBACK TO SAVEPOINT attempt`)
	}

	migrate("down")
	migrate("up")
	require.Equal(t, "running", candidateStatus())

	// The rollup reads the stored outcome, not the executions.
	tx.MustExec(`UPDATE ingestion_processing_runs SET phase = 'TERMINAL', outcome = 'PARTIAL_SUCCESS' WHERE id = 'mig-active'`)
	require.Equal(t, "partial", candidateStatus())
	tx.MustExec(`UPDATE ingestion_processing_runs SET phase = 'PROCESSING', outcome = NULL WHERE id = 'mig-active'`)

	// Executions without a run keep their own rollup.
	tx.MustExec(`
		INSERT INTO ingestion_candidates (
			id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status
		) SELECT 'mig-cand', tenant_id, ingestion_job_id, '8.32', now(), now(), now(), 'RETRIEVED'
		FROM ingestion_candidates WHERE id = 'guard-cand'`)
	tx.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, candidate_id, tenant_id, model_name, status) VALUES
			('mig-runless-a', 'mig-cand', 'guard-tenant', 'a', 'completed'), ('mig-runless-b', 'mig-cand', 'guard-tenant', 'b', 'failed')`)
	var status string
	require.NoError(t, tx.Get(&status, `SELECT processing_status FROM ingestion_candidates WHERE id = 'mig-cand'`))
	require.Equal(t, "partial", status)
	tx.MustExec(`DELETE FROM ingestion_processing_jobs WHERE candidate_id = 'mig-cand'`)
	var empty bool
	require.NoError(t, tx.Get(&empty, `SELECT processing_status IS NULL AND processing_status_at IS NULL FROM ingestion_candidates WHERE id = 'mig-cand'`))
	require.True(t, empty)
}

// rollupDatabase has a run with one execution on each of two candidates of the
// study, committed: these tests need several connections.
func rollupDatabase(t *testing.T) *sqlx.DB {
	t.Helper()
	databaseURL := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	database, err := sqlx.Connect("pgx", databaseURL)
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	clear := func() {
		database.MustExec(`DELETE FROM ingestion_processing_runs WHERE tenant_id = 'rollup-tenant'`)
		database.MustExec(`DELETE FROM ingestion_jobs WHERE tenant_id = 'rollup-tenant'`)
	}
	clear()
	t.Cleanup(clear)
	for _, id := range []string{"rollup-a", "rollup-b"} {
		database.MustExec(`
			INSERT INTO ingestion_jobs (
				id, tenant_id, dicom_modality, container_id, model_id, model_name,
				model_version, modalities, stability_minutes, recent_window_minutes,
				missing_polls_threshold, schedule_start_timestamp, schedule_end_timestamp, status
			) VALUES ($1, 'rollup-tenant', 'XA', $1, $1, $1, 'v1', ARRAY['XA'], 1, 60, 3, now(), now(), 'RUNNING')`, id)
		database.MustExec(`
			INSERT INTO ingestion_candidates (
				id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status
			) VALUES ($1, 'rollup-tenant', $1, '8.7', now(), now(), now(), 'RETRIEVED')`, id)
	}
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('rollup-run', 'rollup-tenant', '8.7', 1, 'AUTO', 'QUEUED')`)
	for _, id := range []string{"rollup-a", "rollup-b"} {
		database.MustExec(`
			INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status)
			VALUES ($1, 'rollup-run', $1, 'rollup-tenant', $1, 'queued')`, id)
	}
	return database
}

func waitForLockWaiters(t *testing.T, database *sqlx.DB, count int, query string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting int
		require.NoError(t, database.Get(&waiting, `
			SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%'`, query))
		return waiting == count
	}, 5*time.Second, 5*time.Millisecond)
}

// The candidates of a run are locked in the order of their IDs, once. The
// execution's own trigger used to lock its candidate first.
func TestRunTransitionLocksCandidatesInOrder(t *testing.T) {
	database := rollupDatabase(t)
	transition := database.MustBegin()
	defer transition.Rollback()
	transition.MustExec(`UPDATE ingestion_processing_jobs SET status = 'running' WHERE id = 'rollup-b'`)

	other := database.MustBegin()
	defer other.Rollback()
	other.MustExec(`UPDATE ingestion_candidates SET last_seen_at = now() WHERE id = 'rollup-a'`)
	done := make(chan error, 1)
	go func() {
		_, err := transition.Exec(`UPDATE ingestion_processing_runs SET phase = 'PROCESSING' WHERE id = 'rollup-run'`)
		done <- err
	}()
	waitForLockWaiters(t, database, 1, "rollup-run")
	_, err := other.Exec(`UPDATE ingestion_candidates SET last_seen_at = now() WHERE id = 'rollup-b'`)
	require.NoError(t, err)
	require.NoError(t, other.Commit())
	require.NoError(t, <-done)
	require.NoError(t, transition.Commit())

	var statuses []string
	require.NoError(t, database.Select(&statuses, `SELECT processing_status FROM ingestion_candidates WHERE tenant_id = 'rollup-tenant'`))
	require.Equal(t, []string{"running", "running"}, statuses)
}

// A transaction that has read the runs can still write them while the index is
// replaced: neither waits for the other.
func TestRunOutcomeMigrationSwapsTheIndexBesideATransaction(t *testing.T) {
	database := rollupDatabase(t)
	live := database.MustBegin()
	defer live.Rollback()
	var phase string
	require.NoError(t, live.Get(&phase, `SELECT phase FROM ingestion_processing_runs WHERE id = 'rollup-run'`))
	done := make(chan error, 1)
	go func() {
		_, err := database.Exec(migrationPart(t, "up", "-- 5. ", ""))
		done <- err
	}()
	waitForLockWaiters(t, database, 1, "skip-retry-")
	_, err := live.Exec(`UPDATE ingestion_processing_runs SET phase = 'PROCESSING' WHERE id = 'rollup-run'`)
	require.NoError(t, err)
	require.NoError(t, live.Commit())
	require.NoError(t, <-done)
}

// A retry that ends while the migration is taken back keeps its outcome.
func TestRunOutcomeMigrationDownKeepsARunThatEndsMeanwhile(t *testing.T) {
	database := rollupDatabase(t)
	t.Cleanup(func() { // before the rows are deleted
		_, err := database.Exec(migrationPart(t, "up", "", ""))
		require.NoError(t, err)
	})
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('skip-retry-rollup', 'rollup-tenant', '8.7', 2, 'AUTO', 'PROCESSING')`)
	live := database.MustBegin()
	defer live.Rollback()
	live.MustExec(`UPDATE ingestion_processing_runs SET phase = 'TERMINAL', outcome = 'SUCCESS' WHERE id = 'skip-retry-rollup'`)
	done := make(chan error, 1)
	go func() {
		_, err := database.Exec(migrationPart(t, "down", "", ""))
		done <- err
	}()
	waitForLockWaiters(t, database, 1, "conflicting_skip_retries")
	require.NoError(t, live.Commit())
	require.NoError(t, <-done)
	var outcome string
	require.NoError(t, database.Get(&outcome, `SELECT outcome FROM ingestion_processing_runs WHERE id = 'skip-retry-rollup'`))
	require.Equal(t, "SUCCESS", outcome)
}
