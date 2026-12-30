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
	const provisionalStudy = "1.2.826.0.1.3680043.8.498.999900010003"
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
	for id, uid := range map[string]string{"partial-cand": study, "partial-cand-2": otherStudy, "partial-cand-3": provisionalStudy} {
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
	row := func(studyUID string) types.WorklistStudyStatus {
		page, err := worklist.ListWorklistStudyStatuses(types.ListWorklistStudyStatuses{
			TenantID: tenant, StudyInstanceUIDs: []string{studyUID}, Limit: 10,
		})
		require.NoError(t, err)
		require.Len(t, page.Studies, 1)
		return page.Studies[0]
	}
	latestOf := func(studyUID string) types.PredictionExecutionRow {
		rows, err := predictions.ListPredictionExecutions(ctx, types.ListPredictionExecutions{
			TenantID: tenant, StudyInstanceUIDs: []string{studyUID}, LatestOnly: true,
		})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0]
	}
	latest := func() types.PredictionExecutionRow { return latestOf(study) }
	// examsWith lists the exams of the AI Predictions page under a status filter.
	examsWith := func(status types.PredictionsExamStatus) []string {
		page, err := predictions.ListPredictionExams(ctx, types.ListPredictionExams{
			TenantID: tenant, Scope: types.PredictionsScopeAll, Status: status, Limit: 10,
		})
		require.NoError(t, err)
		uids := []string{}
		for _, exam := range page.Exams {
			uids = append(uids, exam.StudyInstanceUID)
		}
		return uids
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
	// run, and its coverage once it has a result. It is read whatever the
	// switch says: the query has no form without it.
	require.Equal(t, "partial-exam-0001", *row(study).RunID)
	require.Nil(t, row(study).ExamCoverage, "no result yet")
	endRun("partial-exam-0001", "completed", "", "SUCCESS")
	require.Equal(t, partial(4, "early"), row(study).ExamCoverage)
	require.Equal(t, partial(4, "early"), latest().ExamCoverage)
	require.Contains(t, examsWith(types.PredictionsExamStatusCompleted), study)

	// A later run on a part of the exam that study-service did not start
	// replaces no result on the row.
	_, err = plan("partial-exam-0003", study, "partial-cand", entity.InferenceIngestionProcessingRunTriggerAuto, partial(5, "timeout"))
	require.NoError(t, err)
	endRun("partial-exam-0003", "skipped", "PREREQUISITE_NOT_MET", "NO_RESULT")
	require.Equal(t, "partial-exam-0001", *row(study).RunID, "the run that gave a result stays")
	// Review B2 major 4: the AI Predictions page shows the same run, and
	// its status filters say what the page shows.
	require.Equal(t, "partial-exam-0001", latest().RunID, "the run that gave a result stays on the page too")
	require.Contains(t, examsWith(types.PredictionsExamStatusCompleted), study)
	require.NotContains(t, examsWith(types.PredictionsExamStatusAttention), study)
	// The live event of a run on a part of the exam follows the same rule.
	wholeStands, partialResult, err := repository.PartialRunStanding(ctx, tenant, study, "partial-exam-0003")
	require.NoError(t, err)
	require.False(t, wholeStands)
	require.True(t, partialResult, "an earlier run on a part of the exam gave a result")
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
	require.Equal(t, "partial-run-whole", *row(study).RunID)
	wholeStands, _, err = repository.PartialRunStanding(ctx, tenant, study, "partial-exam-0004")
	require.NoError(t, err)
	require.True(t, wholeStands, "the exam has a run on the whole of it")
	endRun("partial-exam-0004", "completed", "", "SUCCESS")
	require.Equal(t, "partial-run-whole", *row(study).RunID, "a late result on a part of the exam does not take the row")
	_, err = database.Exec(`UPDATE ingestion_processing_jobs SET study_service_job_id = 'ss-whole' WHERE processing_run_id = 'partial-run-whole'`)
	require.NoError(t, err)
	endRun("partial-run-whole", "completed", "", "SUCCESS")
	require.Equal(t, "partial-run-whole", *row(study).RunID)
	require.Equal(t, &whole, row(study).ExamCoverage)
	// The AI Predictions page: the model's line is the run on the whole
	// exam, also when a run on a part of it is newer.
	_, err = database.Exec(`UPDATE ingestion_processing_runs SET run_number = 50 WHERE id = 'partial-exam-0004'`)
	require.NoError(t, err)
	require.Equal(t, "partial-run-whole", latest().RunID)
	require.Equal(t, &whole, latest().ExamCoverage)
	// What api-pacs recorded of the exam's executions, by job and execution.
	records, err := repository.ListStudyExamCoverage(ctx, tenant, study)
	require.NoError(t, err)
	recorded := map[string]*entity.ExamCoverage{}
	for _, record := range records {
		recorded[record.StudyServiceJobID] = record.ExamCoverage
	}
	require.Equal(t, partial(4, "early"), recorded["ss-early"])
	require.Equal(t, &whole, recorded["ss-whole"])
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
	records, err = repository.ListStudyExamCoverage(ctx, tenant, otherStudy)
	require.NoError(t, err)
	require.Empty(t, records, "nothing is recorded of an exam of before")
	// A run declared post-PCI is named without a coverage.
	setPhase := func(phase string) {
		_, err := database.Exec(`UPDATE ingestion_processing_jobs SET procedure_phase = $1 WHERE processing_run_id = 'partial-run-off'`, phase)
		require.NoError(t, err)
	}
	setPhase("post_pci")
	records, err = repository.ListStudyExamCoverage(ctx, tenant, otherStudy)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, "post_pci", records[0].ProcedurePhase)
	require.Nil(t, records[0].ExamCoverage)
	setPhase("diagnostic")

	// Review B2 blocker 2: a result of before the feature (no coverage) is
	// a result on the whole exam, and comes before any run on a part of
	// the exam, whatever their order and whatever the run on a part is: a
	// viewer run, an automatic one, or one that kept the coverage it was
	// born with.
	endRun("partial-run-off", "completed", "", "SUCCESS")
	for index, later := range []struct {
		runID    string
		trigger  entity.InferenceIngestionProcessingRunTrigger
		coverage *entity.ExamCoverage
	}{
		{"partial-viewer-run", entity.InferenceIngestionProcessingRunTriggerViewerRequest, partial(3, "viewer")},
		{"partial-exam-0009", entity.InferenceIngestionProcessingRunTriggerAuto, partial(3, "early")},
		{"partial-run-kept-unknown", entity.InferenceIngestionProcessingRunTriggerViewerRequest, entity.UnknownExamCoverage()},
	} {
		_, err = plan(later.runID, otherStudy, "partial-cand-2", later.trigger, later.coverage)
		require.NoError(t, err, later.runID)
		_, err = database.Exec(`UPDATE ingestion_processing_runs SET run_number = $2 WHERE id = $1`, later.runID, 60+index)
		require.NoError(t, err)
		if later.coverage.IsUnknown() {
			// Still waiting to be sent: not known to be on a part of the exam.
			require.Equal(t, later.runID, latestOf(otherStudy).RunID, "a run that waits is the newest, as before")
		}
		endRun(later.runID, "completed", "", "SUCCESS")
		require.Equal(t, "partial-run-off", latestOf(otherStudy).RunID, "after "+later.runID)
		require.Nil(t, latestOf(otherStudy).ExamCoverage)
		require.Equal(t, "partial-run-off", *row(otherStudy).RunID, "after "+later.runID)
		require.Nil(t, row(otherStudy).ExamCoverage)
		wholeStands, _, err = repository.PartialRunStanding(ctx, tenant, otherStudy, later.runID)
		require.NoError(t, err)
		require.True(t, wholeStands, "the result of before stands for "+later.runID)
	}
	require.Contains(t, examsWith(types.PredictionsExamStatusCompleted), otherStudy)
	// Review B2 major 4 (a): a later run on a part of the exam that was not
	// started does not turn the exam into one that needs attention.
	_, err = plan("partial-viewer-deferred", otherStudy, "partial-cand-2", entity.InferenceIngestionProcessingRunTriggerViewerRequest, partial(2, "viewer"))
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE ingestion_processing_runs SET run_number = 70 WHERE id = 'partial-viewer-deferred'`)
	require.NoError(t, err)
	endRun("partial-viewer-deferred", "skipped", "PREREQUISITE_NOT_MET", "NO_RESULT")
	require.Equal(t, "partial-run-off", latestOf(otherStudy).RunID)
	require.Contains(t, examsWith(types.PredictionsExamStatusCompleted), otherStudy)
	require.NotContains(t, examsWith(types.PredictionsExamStatusAttention), otherStudy)

	// Asked not to give a coverage (the switch is off): an execution that
	// has the one it was born with still takes its own, once.
	_, err = plan("partial-run-born-on", otherStudy, "partial-cand-2", entity.InferenceIngestionProcessingRunTriggerViewerRequest, entity.UnknownExamCoverage())
	require.NoError(t, err)
	taken, err = repository.TakeExecutionExamCoverage(ctx, tenant, "partial-run-born-on", "partial-cand-2", "ModelA", whole, false)
	require.NoError(t, err)
	require.Equal(t, &whole, taken)
	require.Equal(t, &whole, stored("partial-run-born-on"))
	endRun("partial-run-born-on", "completed", "", "SUCCESS")

	taken, err = repository.TakeExecutionExamCoverage(ctx, tenant, "partial-run-off", "partial-cand-2", "ModelA", whole, true)
	require.NoError(t, err)
	require.Equal(t, &whole, taken)

	// A later run on the whole exam that ended before it was sent (it was
	// cancelled, or its model could not be started) is a run on the whole
	// exam that failed, not one on a part of it: the row and the page show
	// it, and a run on a part of the exam does not come before it.
	for index, status := range []string{"cancelled", "failed"} {
		runID := "partial-run-unsent-" + status
		_, err = plan(runID, study, "partial-cand", entity.InferenceIngestionProcessingRunTriggerManualReprocess, entity.UnknownExamCoverage())
		require.NoError(t, err)
		_, err = database.Exec(`UPDATE ingestion_processing_runs SET run_number = $2 WHERE id = $1`, runID, 80+index)
		require.NoError(t, err)
		endRun(runID, status, "", "FAILED")
		require.Equal(t, runID, *row(study).RunID)
		require.Equal(t, runID, latest().RunID)
		wholeStands, _, err = repository.PartialRunStanding(ctx, tenant, study, "partial-exam-0004")
		require.NoError(t, err)
		require.True(t, wholeStands)
	}

	// Research cohorts and the JSON Lines export leave out an exam while its
	// only result was made on a part of it: also when its run on the whole
	// exam waits, no longer once that one has ended, whatever it gave.
	research := func(model string) []string {
		page, err := predictions.ListPredictionExams(ctx, types.ListPredictionExams{
			TenantID: tenant, Scope: types.PredictionsScopeAll, ModelName: model, LeaveOutProvisional: true, Limit: 10,
		})
		require.NoError(t, err)
		uids := []string{}
		for _, exam := range page.Exams {
			require.Equal(t, len(page.Exams), exam.Total, "the count is of these exams")
			uids = append(uids, exam.StudyInstanceUID)
		}
		return uids
	}
	_, err = plan("partial-research-viewer", provisionalStudy, "partial-cand-3", entity.InferenceIngestionProcessingRunTriggerViewerRequest, partial(4, "viewer"))
	require.NoError(t, err)
	endRun("partial-research-viewer", "completed", "", "SUCCESS")
	require.Contains(t, examsWith(types.PredictionsExamStatusAny), provisionalStudy, "the page shows it, marked")
	require.ElementsMatch(t, []string{study, otherStudy}, research(""))
	_, err = plan("partial-research-whole", provisionalStudy, "partial-cand-3", entity.InferenceIngestionProcessingRunTriggerAuto, entity.UnknownExamCoverage())
	require.NoError(t, err)
	require.ElementsMatch(t, []string{study, otherStudy}, research(""), "the run on the whole exam waits")
	_, err = repository.TakeExecutionExamCoverage(ctx, tenant, "partial-research-whole", "partial-cand-3", "ModelA", whole, true)
	require.NoError(t, err)
	endRun("partial-research-whole", "completed", "", "SUCCESS")
	require.ElementsMatch(t, []string{study, otherStudy, provisionalStudy}, research(""))
	require.ElementsMatch(t, []string{study, otherStudy, provisionalStudy}, research("ModelA"))
	require.Empty(t, research("ModelB"))

	// The count of returned reports leaves out the provisional results.
	counted, err := predictions.CountReturnedReports(ctx, types.CountReturnedReports{TenantID: tenant, From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	require.NoError(t, err)
	require.Len(t, counted, 1)
	var final int64
	require.NoError(t, database.Get(&final, `SELECT COUNT(*) FROM ingestion_processing_jobs WHERE tenant_id = $1 AND status = 'completed' AND exam_coverage->>'kind' = 'whole'`, tenant))
	require.EqualValues(t, final, counted[0].CompletedCount)
	require.Positive(t, final)

	// study-service runs a skipped job again: a job on a part of the exam
	// opens no run here, which would read as one on the whole exam; one on
	// the whole exam does, also when a run on a part of it came since.
	retry := func(jobID, retried string) types.OpenSkipRetryRunResult {
		opened, err := repository.OpenSkipRetryRun(ctx, types.OpenSkipRetryRun{TenantID: tenant, StudyInstanceUID: otherStudy,
			CandidateID: "partial-cand-2", StudyServiceJobID: jobID, RetryOfJobID: retried, ExecutionID: jobID + "-exec"})
		require.NoError(t, err)
		return opened
	}
	_, err = database.Exec(`UPDATE ingestion_processing_jobs SET study_service_job_id = 'ss-part-skipped' WHERE processing_run_id = 'partial-viewer-deferred'`)
	require.NoError(t, err)
	require.Equal(t, "the retried execution is on a part of the exam", retry("ss-part-again", "ss-part-skipped").Reason)
	_, err = plan("partial-run-skipped", otherStudy, "partial-cand-2", entity.InferenceIngestionProcessingRunTriggerManualReprocess, &whole)
	require.NoError(t, err)
	_, err = database.Exec(`UPDATE ingestion_processing_jobs SET study_service_job_id = 'ss-whole-skipped' WHERE processing_run_id = 'partial-run-skipped'`)
	require.NoError(t, err)
	endRun("partial-run-skipped", "skipped", "PREREQUISITE_NOT_MET", "NO_RESULT")
	_, err = plan("partial-viewer-after", otherStudy, "partial-cand-2", entity.InferenceIngestionProcessingRunTriggerViewerRequest, partial(4, "viewer"))
	require.NoError(t, err)
	endRun("partial-viewer-after", "completed", "", "SUCCESS")
	require.True(t, retry("ss-whole-again", "ss-whole-skipped").Created)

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
