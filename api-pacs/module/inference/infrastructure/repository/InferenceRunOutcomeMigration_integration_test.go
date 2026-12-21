package repository

import (
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const runOutcomeMigration = "../../../../infrastructures/database/postgresql/migrations/000030_run_outcome"

// The migration gives every finished run the outcome of the Go aggregate and
// every candidate the status of its latest run, and can be taken back and
// applied again.
func TestRunOutcomeMigrationRepairsExistingRows(t *testing.T) {
	tx := executionGuardTx(t)
	migrate := func(direction string) {
		t.Helper()
		script, err := os.ReadFile(runOutcomeMigration + "." + direction + ".sql")
		require.NoError(t, err)
		// The test rolls everything back, so it keeps its own transaction.
		_, err = tx.Exec(regexp.MustCompile(`(?m)^(BEGIN|COMMIT);$`).ReplaceAllString(string(script), ""))
		require.NoError(t, err, direction)
	}
	migrate("down")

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
