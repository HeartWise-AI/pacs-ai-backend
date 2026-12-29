package repository

import (
	"context"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"api-pacs/module/inference/infrastructure/repository/types"
)

// TestPartialExamAgainstPostgreSQL checks, on a migrated database, the
// records of the runs made on a partial exam (migration 000035): what a
// candidate's runs were, which results are marked as based on a partial
// exam and until when, the clock of an exam that stopped arriving, and the
// work list row of an exam whose last run was not started. All identifiers
// are synthetic; the fixture rows are removed at the end.
func TestPartialExamAgainstPostgreSQL(t *testing.T) {
	databaseURL := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	database, err := sqlx.Connect("pgx", databaseURL)
	require.NoError(t, err)
	defer database.Close()
	ctx := context.Background()
	handler := &expiryIntegrationHandler{database: database}
	repository := InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler}
	worklist := InferenceQueryRepository{PostgresSQLDBHandlerInterface: handler}

	const tenant, study = "partial-tenant", "1.2.826.0.1.3680043.8.498.999900010001"
	cleanup := func() {
		for _, statement := range []string{
			`DELETE FROM ingestion_partial_exam_runs WHERE tenant_id = $1`,
			`DELETE FROM ingestion_partial_exam_progress WHERE tenant_id = $1`,
			`DELETE FROM ingestion_processing_jobs WHERE tenant_id = $1`,
			`DELETE FROM ingestion_processing_runs WHERE tenant_id = $1`,
			`DELETE FROM ingestion_candidates WHERE tenant_id = $1`,
			`DELETE FROM ingestion_jobs WHERE tenant_id = $1`,
		} {
			_, _ = database.Exec(statement, tenant)
		}
	}
	cleanup()
	defer cleanup()

	now := time.Now().UTC().Truncate(time.Microsecond)
	_, err = database.Exec(`
		INSERT INTO ingestion_jobs (
			id, tenant_id, dicom_modality, container_id, model_id, model_name,
			model_version, modalities, stability_minutes, recent_window_minutes,
			missing_polls_threshold, schedule_start_timestamp,
			schedule_end_timestamp, status, created_at, updated_at
		) VALUES ('partial-job', $1, 'XA', 'container', 'model', 'ModelA', 'v1',
			ARRAY['XA'], 1, 60, 3, $2, $3, 'RUNNING', $2, $2)
	`, tenant, now, now.Add(time.Hour))
	require.NoError(t, err)
	_, err = database.Exec(`
		INSERT INTO ingestion_candidates (
			id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at,
			last_changed_at, missing_polls, status, created_at, updated_at
		) VALUES ('partial-cand', $1, 'partial-job', $2, $3, $3, $3, 0, 'RETRIEVAL_QUEUED', $3, $3)
	`, tenant, study, now)
	require.NoError(t, err)
	addRun := func(id string, number int) {
		_, err := database.Exec(`
			INSERT INTO ingestion_processing_runs (
				id, tenant_id, study_instance_uid, run_number, run_trigger, phase,
				attention_required, attention_reasons, version, created_at, updated_at
			) VALUES ($1, $2, $3, $4, 'AUTO', 'QUEUED', FALSE, '[]', 1, $5, $5)
		`, id, tenant, study, number, now)
		require.NoError(t, err)
		_, err = database.Exec(`
			INSERT INTO ingestion_processing_jobs (
				id, processing_run_id, candidate_id, tenant_id, model_name, status, created_at, updated_at
			) VALUES ($1, $2, 'partial-cand', $3, 'ModelA', 'pending', $4, $4)
		`, id+"-exec", id, tenant, now)
		require.NoError(t, err)
	}
	// A study has one study-wide run at a time: a run ends before the next.
	endRun := func(id, status, skip, outcome string) {
		_, err := database.Exec(`UPDATE ingestion_processing_jobs SET status = CAST($2 AS inference_ingestion_processing_job_status), skip_reason_code = NULLIF($3, '') WHERE processing_run_id = $1`, id, status, skip)
		require.NoError(t, err)
		_, err = database.Exec(`UPDATE ingestion_processing_runs SET phase = 'TERMINAL', outcome = CAST($2 AS inference_ingestion_processing_run_outcome) WHERE id = $1`, id, outcome)
		require.NoError(t, err)
	}
	record := func(run, origin, state string, complete int) types.PartialExamRun {
		return types.PartialExamRun{
			TenantID: tenant, StudyInstanceUID: study, ProcessingRunID: run, CandidateID: "partial-cand", ModelName: "ModelA",
			Origin: origin, State: state, CompleteSeries: complete, AnnouncedSeries: 6, MinimumSeries: 4,
		}
	}
	listed := func() []types.PartialExamRun {
		runs, err := repository.ListPartialExamRuns(ctx, tenant, "partial-cand", "ModelA")
		require.NoError(t, err)
		return runs
	}
	marks := func() []types.PartialExamMark {
		found, err := repository.ListPartialExamMarks(ctx, tenant, []string{study, "1.2.826.0.1.3680043.8.498.999900010002"})
		require.NoError(t, err)
		return found
	}
	row := func(without bool) types.WorklistStudyStatus {
		page, err := worklist.ListWorklistStudyStatuses(types.ListWorklistStudyStatuses{
			TenantID: tenant, Limit: 10, WithoutDeferredPartialRuns: without,
		})
		require.NoError(t, err)
		require.Len(t, page.Studies, 1)
		return page.Studies[0]
	}

	require.Empty(t, listed())
	require.Empty(t, marks())

	// A run is claimed, then sent: its record says so, with the status of
	// its execution.
	addRun("partial-run-1", 1)
	require.NoError(t, repository.RecordPartialExamRun(ctx, record("partial-run-1", types.PartialExamOriginTimeout, types.PartialExamStateClaimed, 2)))
	runs := listed()
	require.Len(t, runs, 1)
	require.Equal(t, []interface{}{"timeout", "claimed", 2, 6, 4, false, "pending", ""},
		[]interface{}{runs[0].Origin, runs[0].State, runs[0].CompleteSeries, runs[0].AnnouncedSeries, runs[0].MinimumSeries, runs[0].Abandoned, runs[0].ExecutionStatus, runs[0].SkipReasonCode})
	// Claimed and never sent, past the claim lifetime: abandoned.
	_, err = database.Exec(`UPDATE ingestion_partial_exam_runs SET created_at = created_at - make_interval(secs => $2) WHERE tenant_id = $1`, tenant, dispatchClaimLifetimeSeconds+5)
	require.NoError(t, err)
	require.True(t, listed()[0].Abandoned)
	// Recorded again (the run is sent after a restart): no longer abandoned.
	require.NoError(t, repository.RecordPartialExamRun(ctx, record("partial-run-1", types.PartialExamOriginTimeout, types.PartialExamStateClaimed, 2)))
	require.False(t, listed()[0].Abandoned)
	require.NoError(t, repository.SetPartialExamRunState(ctx, tenant, "partial-run-1", "partial-cand", "ModelA", types.PartialExamStateSent))
	_, err = database.Exec(`UPDATE ingestion_partial_exam_runs SET created_at = created_at - make_interval(secs => $2) WHERE tenant_id = $1`, tenant, dispatchClaimLifetimeSeconds+5)
	require.NoError(t, err)
	require.False(t, listed()[0].Abandoned, "a run that was sent is not abandoned, however old")

	// No mark while the run has no result; one once it has.
	require.Empty(t, marks())
	endRun("partial-run-1", "completed", "", "SUCCESS")
	found := marks()
	require.Len(t, found, 1)
	require.Equal(t, types.PartialExamMark{
		StudyInstanceUID: study, ProcessingRunID: "partial-run-1", CandidateID: "partial-cand", ModelName: "ModelA",
		Origin: "timeout", CompleteSeries: 2, AnnouncedSeries: 6, MinimumSeries: 4,
	}, found[0])
	require.Equal(t, "partial-run-1", *row(true).RunID)

	// A later run on the partial exam that study-service did not start:
	// the mark of the first stays, and the work list keeps showing the run
	// that has the result (with the switch; without it, as before).
	addRun("partial-run-2", 2)
	require.NoError(t, repository.RecordPartialExamRun(ctx, record("partial-run-2", types.PartialExamOriginEarly, types.PartialExamStateSent, 4)))
	endRun("partial-run-2", "skipped", "PREREQUISITE_NOT_MET", "NO_RESULT")
	runs = listed()
	require.Len(t, runs, 2)
	require.Equal(t, []string{"skipped", "PREREQUISITE_NOT_MET"}, []string{runs[1].ExecutionStatus, runs[1].SkipReasonCode})
	require.Len(t, marks(), 1)
	require.Equal(t, "partial-run-1", *row(true).RunID, "a run that was not started is not the status of an exam that has a result")
	require.Equal(t, "partial-run-2", *row(false).RunID, "with the switch off the tables are not read: as before")
	require.NoError(t, repository.SetPartialExamRunState(ctx, tenant, "partial-run-2", "partial-cand", "ModelA", types.PartialExamStateDeferred))
	require.Equal(t, "partial-run-1", *row(true).RunID)

	// The run on the whole exam: waiting, running or failed, it changes
	// nothing; the mark goes when its result exists.
	addRun("partial-run-3", 3)
	require.Len(t, marks(), 1, "a run on the whole exam that is only waiting")
	_, err = database.Exec(`UPDATE ingestion_processing_jobs SET status = 'running', study_service_job_id = 'ss-3' WHERE processing_run_id = 'partial-run-3'`)
	require.NoError(t, err)
	require.Len(t, marks(), 1, "sent and running")
	endRun("partial-run-3", "failed", "", "FAILED")
	require.Len(t, marks(), 1, "a failed run on the whole exam gives no result")
	addRun("partial-run-4", 4)
	_, err = database.Exec(`UPDATE ingestion_processing_runs SET run_trigger = 'VIEWER_REQUEST' WHERE id = 'partial-run-4'`)
	require.NoError(t, err)
	endRun("partial-run-4", "completed", "", "SUCCESS")
	require.Len(t, marks(), 1, "a run a user asked from the viewer may be on picked series: not the whole exam")
	addRun("partial-run-5", 5)
	endRun("partial-run-5", "completed", "", "SUCCESS")
	require.Empty(t, marks(), "the result of the whole exam exists")

	// A record that is removed (the run became the run on the whole exam).
	require.NoError(t, repository.SetPartialExamRunState(ctx, tenant, "partial-run-2", "partial-cand", "ModelA", ""))
	require.Len(t, listed(), 1)

	// The clock: unchanged while the number of complete series is the same,
	// started over when it changes; old clocks are removed.
	unchanged, err := repository.NotePartialExamProgress(ctx, tenant, "partial-cand", "ModelA", 2)
	require.NoError(t, err)
	require.Less(t, unchanged, 5*time.Second)
	_, err = database.Exec(`UPDATE ingestion_partial_exam_progress SET changed_at = changed_at - interval '400 seconds' WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	unchanged, err = repository.NotePartialExamProgress(ctx, tenant, "partial-cand", "ModelA", 2)
	require.NoError(t, err)
	require.GreaterOrEqual(t, unchanged, 400*time.Second)
	unchanged, err = repository.NotePartialExamProgress(ctx, tenant, "partial-cand", "ModelA", 3)
	require.NoError(t, err)
	require.Less(t, unchanged, 5*time.Second)
	_, err = database.Exec(`UPDATE ingestion_partial_exam_progress SET changed_at = changed_at - interval '61 days' WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	_, err = repository.NotePartialExamProgress(ctx, tenant, "another-cand", "ModelA", 1)
	require.NoError(t, err)
	var clocks int
	require.NoError(t, database.Get(&clocks, `SELECT COUNT(*) FROM ingestion_partial_exam_progress WHERE candidate_id = 'partial-cand'`))
	require.Zero(t, clocks)
	_, _ = database.Exec(`DELETE FROM ingestion_partial_exam_progress WHERE candidate_id = 'another-cand'`)
}
