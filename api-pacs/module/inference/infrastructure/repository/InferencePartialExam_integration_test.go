package repository

import (
	"context"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// partialExamIntegrationHandler also reads one row, as the handler of the
// application does (a missing row is sql.ErrNoRows).
type partialExamIntegrationHandler struct{ expiryIntegrationHandler }

func (handler *partialExamIntegrationHandler) QueryRow(statement string, model interface{}, target interface{}) error {
	prepared, err := handler.database.PrepareNamed(statement)
	if err != nil {
		return err
	}
	defer prepared.Close()
	return prepared.Get(target, model)
}

// TestPartialExamAgainstPostgreSQL checks, on a migrated database, what
// migration 000035 keeps of the runs made on a partial exam: the coverage
// of an execution, written with it and taken once; the run on a partial
// exam beside the exam's study-wide run; what a candidate's runs on a
// partial exam were; the run and the result the work list and the AI
// Predictions page show; the clock of an exam that stopped arriving; the
// rule kept of a model. All identifiers are synthetic; the fixture rows are
// removed at the end.
func TestPartialExamAgainstPostgreSQL(t *testing.T) {
	databaseURL := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	database, err := sqlx.Connect("pgx", databaseURL)
	require.NoError(t, err)
	defer database.Close()
	ctx := context.Background()
	handler := &partialExamIntegrationHandler{expiryIntegrationHandler{database: database}}
	repository := InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler}
	worklist := InferenceQueryRepository{PostgresSQLDBHandlerInterface: handler}
	predictions := InferencePredictionsRepository{PostgresSQLDBHandlerInterface: handler}

	const tenant, study, otherStudy = "partial-tenant", "1.2.826.0.1.3680043.8.498.999900010001", "1.2.826.0.1.3680043.8.498.999900010002"
	cleanup := func() {
		for _, statement := range []string{
			`DELETE FROM ingestion_partial_exam_progress WHERE tenant_id = $1`,
			`DELETE FROM ingestion_dispatch_claims WHERE tenant_id = $1`,
			`DELETE FROM ingestion_processing_jobs WHERE tenant_id = $1`,
			`DELETE FROM ingestion_processing_runs WHERE tenant_id = $1`,
			`DELETE FROM ingestion_candidates WHERE tenant_id = $1`,
			`DELETE FROM ingestion_jobs WHERE tenant_id = $1`,
		} {
			_, _ = database.Exec(statement, tenant)
		}
		_, _ = database.Exec(`DELETE FROM ingestion_partial_exam_rules WHERE container_id LIKE 'partial-container%'`)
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
	for id, uid := range map[string]string{"partial-cand": study, "partial-cand-2": otherStudy} {
		_, err = database.Exec(`
			INSERT INTO ingestion_candidates (
				id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at,
				last_changed_at, missing_polls, status, created_at, updated_at
			) VALUES ($1, $2, 'partial-job', $3, $4, $4, $4, 0, 'RETRIEVAL_QUEUED', $4, $4)
		`, id, tenant, uid, now)
		require.NoError(t, err)
	}
	modality := "XA"
	plan := func(runID, studyUID, candidate string, trigger entity.InferenceIngestionProcessingRunTrigger, coverage *entity.ExamCoverage) (types.CreateInferenceIngestionProcessingRunPlanResult, error) {
		return repository.CreateProcessingRunPlan(ctx, types.CreateInferenceIngestionProcessingRunPlan{
			Run: types.CreateInferenceIngestionProcessingRun{
				ID: runID, TenantID: tenant, StudyInstanceUID: studyUID, RunTrigger: trigger, Phase: entity.InferenceIngestionProcessingRunPhaseQueued,
			},
			Executions: []types.CreateInferenceIngestionProcessingExecution{{
				ID: runID + "-exec", CandidateID: candidate, ModelName: "ModelA", Modality: &modality, ExamCoverage: coverage,
			}},
		})
	}
	endRun := func(id, status, skip, outcome string) {
		_, err := database.Exec(`UPDATE ingestion_processing_jobs SET status = CAST($2 AS inference_ingestion_processing_job_status), skip_reason_code = NULLIF($3, ''), completed_at = CURRENT_TIMESTAMP WHERE processing_run_id = $1`, id, status, skip)
		require.NoError(t, err)
		_, err = database.Exec(`UPDATE ingestion_processing_runs SET phase = 'TERMINAL', outcome = CAST($2 AS inference_ingestion_processing_run_outcome) WHERE id = $1`, id, outcome)
		require.NoError(t, err)
	}
	stored := func(runID string) *entity.ExamCoverage {
		var row struct {
			ExamCoverage *entity.ExamCoverage `db:"exam_coverage"`
		}
		require.NoError(t, database.Get(&row, `SELECT exam_coverage FROM ingestion_processing_jobs WHERE processing_run_id = $1`, runID))
		return row.ExamCoverage
	}
	count := func(n int) *int { return &n }
	partial := func(read int, reason string) *entity.ExamCoverage {
		return &entity.ExamCoverage{Kind: entity.ExamCoveragePartial, SeriesRead: count(read), SeriesAnnounced: count(6), Reason: reason}
	}
	whole := entity.ExamCoverage{Kind: entity.ExamCoverageWhole, Reason: entity.ExamCoverageReasonCompleteExam}
	listed := func() []types.PartialExamExecution {
		executions, err := repository.ListPartialExamExecutions(ctx, tenant, "partial-cand", "ModelA")
		require.NoError(t, err)
		return executions
	}
	row := func(with bool, studyUID string) types.WorklistStudyStatus {
		page, err := worklist.ListWorklistStudyStatuses(types.ListWorklistStudyStatuses{
			TenantID: tenant, StudyInstanceUIDs: []string{studyUID}, Limit: 10, WithExamCoverage: with,
		})
		require.NoError(t, err)
		require.Len(t, page.Studies, 1)
		return page.Studies[0]
	}
	latest := func(with bool) types.PredictionExecutionRow {
		rows, err := predictions.ListPredictionExecutions(ctx, types.ListPredictionExecutions{
			TenantID: tenant, StudyInstanceUIDs: []string{study}, LatestOnly: true, WithExamCoverage: with,
		})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0]
	}

	require.Empty(t, listed())

	// A run on a part of the exam: its execution says so in the row that
	// creates it. A run of its own id, with the trigger of an automatic run.
	early, err := plan("partial-exam-0001", study, "partial-cand", entity.InferenceIngestionProcessingRunTriggerAuto, partial(4, "early"))
	require.NoError(t, err)
	require.True(t, early.Created)
	require.Equal(t, partial(4, "early"), early.Executions[0].ExamCoverage, "returned as stored")
	require.Equal(t, partial(4, "early"), stored("partial-exam-0001"))
	_, err = repository.SelectActiveProcessingRun(ctx, tenant, study)
	require.EqualError(t, err, apiError.MissingRecord, "it is not the exam's study-wide run")
	_, err = repository.SelectLatestStudyWideProcessingRun(ctx, tenant, study)
	require.EqualError(t, err, apiError.MissingRecord)
	// The model runs once at a time on the exam: no second run on a part of it.
	_, err = plan("partial-exam-0002", study, "partial-cand", entity.InferenceIngestionProcessingRunTriggerAuto, partial(5, "early"))
	require.Error(t, err, "the model is running on the exam")

	// What was sent is said once: the coverage of the run is not replaced.
	taken, err := repository.TakeExecutionExamCoverage(ctx, tenant, "partial-exam-0001", "partial-cand", "ModelA", whole, true)
	require.NoError(t, err)
	require.Equal(t, partial(4, "early"), taken)
	require.Equal(t, partial(4, "early"), stored("partial-exam-0001"))
	_, err = repository.TakeExecutionExamCoverage(ctx, tenant, "no-such-run", "partial-cand", "ModelA", whole, true)
	require.EqualError(t, err, apiError.MissingRecord)
	// The database refuses a coverage that is not one.
	_, err = database.Exec(`UPDATE ingestion_processing_jobs SET exam_coverage = '{"kind":"final","reason":"x"}' WHERE processing_run_id = 'partial-exam-0001'`)
	require.Error(t, err)
	_, err = database.Exec(`UPDATE ingestion_processing_jobs SET exam_coverage = '"whole"' WHERE processing_run_id = 'partial-exam-0001'`)
	require.Error(t, err)

	executions := listed()
	require.Len(t, executions, 1)
	require.Equal(t, types.PartialExamExecution{
		ExecutionID: "partial-exam-0001-exec", ProcessingRunID: "partial-exam-0001", ExamCoverage: partial(4, "early"), Status: "pending",
	}, executions[0])
	exists, err := repository.WholeExamExecutionExists(ctx, tenant, study, "ModelA")
	require.NoError(t, err)
	require.False(t, exists)
	jobIDs, err := repository.PartialExamJobIDs(ctx, tenant, study, "ModelA")
	require.NoError(t, err)
	require.Empty(t, jobIDs, "not sent yet")
	_, err = database.Exec(`UPDATE ingestion_processing_jobs SET status = 'running', study_service_job_id = 'ss-early' WHERE processing_run_id = 'partial-exam-0001'`)
	require.NoError(t, err)
	require.True(t, listed()[0].Sent)
	jobIDs, err = repository.PartialExamJobIDs(ctx, tenant, study, "ModelA")
	require.NoError(t, err)
	require.Equal(t, []string{"ss-early"}, jobIDs)

	// The work list row of an exam whose only run is on a part of it: that
	// run, and its coverage once it has a result. Without the switch the
	// column is not read.
	require.Equal(t, "partial-exam-0001", *row(true, study).RunID)
	require.Nil(t, row(true, study).ExamCoverage, "no result yet")
	endRun("partial-exam-0001", "completed", "", "SUCCESS")
	require.Equal(t, partial(4, "early"), row(true, study).ExamCoverage)
	require.Nil(t, row(false, study).ExamCoverage)
	require.Equal(t, partial(4, "early"), latest(true).ExamCoverage)
	require.Nil(t, latest(false).ExamCoverage)

	// A later run on a part of the exam that study-service did not start
	// replaces no result on the row.
	_, err = plan("partial-exam-0003", study, "partial-cand", entity.InferenceIngestionProcessingRunTriggerAuto, partial(5, "timeout"))
	require.NoError(t, err)
	endRun("partial-exam-0003", "skipped", "PREREQUISITE_NOT_MET", "NO_RESULT")
	require.Equal(t, "partial-exam-0001", *row(true, study).RunID, "the run that gave a result stays")
	require.Equal(t, "partial-exam-0003", *row(false, study).RunID, "without the switch: the newest run, as before")
	require.Len(t, listed(), 2)
	require.Equal(t, []string{"skipped", "PREREQUISITE_NOT_MET"}, []string{listed()[1].Status, listed()[1].SkipReasonCode})

	// The exam's study-wide run opens while a run on a part of it is open:
	// both exist (review B2: the run on the whole exam never waits for, or
	// is refused because of, the other), and a second study-wide run is
	// still refused.
	_, err = plan("partial-exam-0004", study, "partial-cand", entity.InferenceIngestionProcessingRunTriggerAuto, partial(5, "early"))
	require.NoError(t, err)
	wholeRun, err := plan("partial-run-whole", study, "partial-cand", entity.InferenceIngestionProcessingRunTriggerAuto, entity.UnknownExamCoverage())
	require.NoError(t, err)
	require.True(t, wholeRun.Created)
	active, err := repository.SelectActiveProcessingRun(ctx, tenant, study)
	require.NoError(t, err)
	require.Equal(t, "partial-run-whole", active.ID)
	_, err = database.Exec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase, attention_required, attention_reasons, version, created_at, updated_at)
		VALUES ('partial-run-second-whole', $1, $2, 99, 'AUTO', 'QUEUED', FALSE, '[]', 1, $3, $3)`, tenant, study, now)
	require.Error(t, err, "one open study-wide run per exam")

	// The execution of the run on the whole exam is born provisional, and
	// counts as a run on the whole exam that will give a result: no new
	// run on a part of the exam is made. It takes its coverage once.
	require.True(t, stored("partial-run-whole").IsUnknown())
	exists, err = repository.WholeExamExecutionExists(ctx, tenant, study, "ModelA")
	require.NoError(t, err)
	require.True(t, exists)
	taken, err = repository.TakeExecutionExamCoverage(ctx, tenant, "partial-run-whole", "partial-cand", "ModelA", whole, true)
	require.NoError(t, err)
	require.Equal(t, &whole, taken)
	taken, err = repository.TakeExecutionExamCoverage(ctx, tenant, "partial-run-whole", "partial-cand", "ModelA", *partial(1, "timeout"), true)
	require.NoError(t, err)
	require.Equal(t, &whole, taken, "never changed afterwards")
	// The row of the exam is the study-wide run's from then on, whatever
	// the runs on a part of the exam become, and its result is final.
	require.Equal(t, "partial-run-whole", *row(true, study).RunID)
	endRun("partial-exam-0004", "completed", "", "SUCCESS")
	require.Equal(t, "partial-run-whole", *row(true, study).RunID, "a late result on a part of the exam does not take the row")
	_, err = database.Exec(`UPDATE ingestion_processing_jobs SET study_service_job_id = 'ss-whole' WHERE processing_run_id = 'partial-run-whole'`)
	require.NoError(t, err)
	endRun("partial-run-whole", "completed", "", "SUCCESS")
	require.Equal(t, "partial-run-whole", *row(true, study).RunID)
	require.Equal(t, &whole, row(true, study).ExamCoverage)
	// The AI Predictions page: the model's line is the run on the whole
	// exam, also when a run on a part of it is newer.
	_, err = database.Exec(`UPDATE ingestion_processing_runs SET run_number = 50 WHERE id = 'partial-exam-0004'`)
	require.NoError(t, err)
	require.Equal(t, "partial-run-whole", latest(true).RunID)
	require.Equal(t, &whole, latest(true).ExamCoverage)
	require.Equal(t, "partial-exam-0004", latest(false).RunID, "without the switch: the newest run, as before")
	jobIDs, err = repository.PartialExamJobIDs(ctx, tenant, study, "ModelA")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"ss-early"}, jobIDs, "the job of the run on the whole exam is not one of them")

	// An execution created with the switch off has no coverage; it is
	// given one only when asked to (it is sent with the switch on).
	off, err := plan("partial-run-off", otherStudy, "partial-cand-2", entity.InferenceIngestionProcessingRunTriggerAuto, nil)
	require.NoError(t, err)
	require.Nil(t, off.Executions[0].ExamCoverage)
	taken, err = repository.TakeExecutionExamCoverage(ctx, tenant, "partial-run-off", "partial-cand-2", "ModelA", whole, false)
	require.NoError(t, err)
	require.Nil(t, taken)
	require.Nil(t, stored("partial-run-off"))
	exists, err = repository.WholeExamExecutionExists(ctx, tenant, otherStudy, "ModelA")
	require.NoError(t, err)
	require.True(t, exists, "an execution of before is a run on the whole exam")
	taken, err = repository.TakeExecutionExamCoverage(ctx, tenant, "partial-run-off", "partial-cand-2", "ModelA", whole, true)
	require.NoError(t, err)
	require.Equal(t, &whole, taken)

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

	// The rule kept of a model's container.
	_, _, found, err := repository.LoadPartialExamRule(ctx, "partial-container")
	require.NoError(t, err)
	require.False(t, found)
	require.NoError(t, repository.SavePartialExamRule(ctx, "partial-container", "1.0.0", []byte(`{"minimum_series":4}`)))
	require.NoError(t, repository.SavePartialExamRule(ctx, "partial-container", "1.1.0", []byte(`null`)))
	version, block, found, err := repository.LoadPartialExamRule(ctx, "partial-container")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "1.1.0", version)
	require.Equal(t, "null", string(block))
}
