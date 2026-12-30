package repository

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

func TestWithoutAHiddenModelTheStatementsAreAsBefore(t *testing.T) {
	for _, setting := range []string{"", "CardioSyntax=DeepCORO-SYNTAX", "CardioSyntax=DeepCORO-SYNTAX:hiden"} {
		t.Setenv(entity.RetiredModelsVariable, setting)
		args := map[string]interface{}{}
		require.Empty(t, hiddenModelsFilter("j", args)+hiddenRunsFilter("r", args)+hiddenCandidatesFilter("c", args))
		require.Empty(t, args)
	}
}

// Four exams, in a rolled-back transaction: one with a run of the hidden model
// and another one, one with a run of the hidden model only (its newest run is
// another model's), one where only the hidden model ran, and one whose only
// candidate waits under the hidden model's ingestion job.
func TestHiddenModelsAreLeftOutOfWhatIsListed(t *testing.T) {
	databaseURL := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	database, err := sqlx.Connect("pgx", databaseURL)
	require.NoError(t, err)
	defer database.Close()
	tx, err := database.Beginx()
	require.NoError(t, err)
	defer tx.Rollback()
	handler := &worklistIntegrationTxHandler{tx: tx}
	now := time.Now().UTC().Truncate(time.Microsecond)
	exec := func(statement string, args ...interface{}) {
		t.Helper()
		_, err := tx.Exec(statement, args...)
		require.NoError(t, err)
	}
	for _, job := range []struct{ id, model string }{{"hid-job-old", "CardioSyntax"}, {"hid-job-new", "DeepCORO-JEPA"}} {
		exec(`INSERT INTO ingestion_jobs (id, tenant_id, dicom_modality, container_id, model_id, model_name, model_version, modalities,
				schedule_start_timestamp, schedule_end_timestamp, status, created_at, updated_at)
			VALUES ($1, 'hid-tenant', 'XA', 'c', 'm', $2, 'v1', ARRAY['XA'], $3, $4, 'RUNNING', $3, $3)`, job.id, job.model, now, now.Add(time.Hour))
	}
	candidate := func(id, job, study, status string, at time.Time) {
		exec(`INSERT INTO ingestion_candidates (id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, missing_polls, status, created_at, updated_at)
			VALUES ($1, 'hid-tenant', $2, $3, $5, $5, $5, 0, $4, $5, $5)`, id, job, study, status, at)
	}
	run := func(id, study string, number int, phase string, outcome interface{}) {
		exec(`INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase, outcome, attention_required, attention_reasons, version, created_at, updated_at)
			VALUES ($1, 'hid-tenant', $2, $3, 'AUTO', $4, $5, FALSE, '[]', 1, $6, $6)`, id, study, number, phase, outcome, now.Add(time.Duration(number)*time.Minute))
	}
	execution := func(id, runID, candidateID, model, status string) {
		exec(`INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status, created_at, updated_at)
			VALUES ($1, $2, $3, 'hid-tenant', $4, $5, $6, $6)`, id, runID, candidateID, model, status, now)
	}
	candidate("hid-c1-new", "hid-job-new", "8.1", "RETRIEVED", now)
	candidate("hid-c1-old", "hid-job-old", "8.1", "STABLE", now.Add(time.Minute))
	run("hid-r1", "8.1", 1, "PROCESSING", nil)
	execution("hid-e1", "hid-r1", "hid-c1-old", "CardioSyntax", "running")
	execution("hid-e2", "hid-r1", "hid-c1-new", "DeepCORO-JEPA", "completed")
	candidate("hid-c2-new", "hid-job-new", "8.2", "RETRIEVED", now)
	run("hid-r2", "8.2", 1, "TERMINAL", "SUCCESS")
	execution("hid-e3", "hid-r2", "hid-c2-new", "DeepCORO-JEPA", "completed")
	run("hid-r3", "8.2", 2, "TERMINAL", "FAILED")
	execution("hid-e4", "hid-r3", "hid-c2-new", "CardioSyntax", "failed")
	candidate("hid-c3-old", "hid-job-old", "8.3", "RETRIEVED", now)
	run("hid-r4", "8.3", 1, "TERMINAL", "SUCCESS")
	execution("hid-e5", "hid-r4", "hid-c3-old", "CardioSyntax", "completed")
	candidate("hid-c4-old", "hid-job-old", "8.4", "GROWING", now)

	ctx := context.Background()
	statuses := InferenceQueryRepository{PostgresSQLDBHandlerInterface: handler}
	runs := InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler}
	predictions := InferencePredictionsRepository{PostgresSQLDBHandlerInterface: handler}
	studies := []string{"8.1", "8.2", "8.3", "8.4"}
	type listed struct {
		statuses   map[string]types.WorklistStudyStatus
		history    int
		exams      int
		executions int
		launchers  int
		returned   int
	}
	list := func() listed {
		t.Helper()
		out := listed{statuses: map[string]types.WorklistStudyStatus{}}
		page, err := statuses.ListWorklistStudyStatuses(types.ListWorklistStudyStatuses{TenantID: "hid-tenant", Limit: 10})
		require.NoError(t, err)
		for _, status := range page.Studies {
			out.statuses[status.StudyInstanceUID] = status
		}
		history, err := runs.ListProcessingRunHistoryPage(ctx, types.ListInferenceIngestionProcessingRuns{TenantID: "hid-tenant", StudyInstanceUID: "8.2", Limit: 1})
		require.NoError(t, err)
		require.Len(t, history.Runs, 1)
		out.history = history.Runs[0].RunNumber
		exams, err := predictions.ListPredictionExams(ctx, types.ListPredictionExams{TenantID: "hid-tenant", Scope: types.PredictionsScopeAll, Limit: 10})
		require.NoError(t, err)
		out.exams = exams.Total
		for _, latest := range []bool{true, false} {
			executions, err := predictions.ListPredictionExecutions(ctx, types.ListPredictionExecutions{TenantID: "hid-tenant", StudyInstanceUIDs: studies, LatestOnly: latest})
			require.NoError(t, err)
			out.executions = len(executions)
		}
		launchers, err := predictions.ListPredictionLaunchers(ctx, "hid-tenant", studies)
		require.NoError(t, err)
		out.launchers = len(launchers)
		returned, err := predictions.ListPredictionModelHistory(ctx, types.ListPredictionModelHistory{TenantID: "hid-tenant", StudyInstanceUID: "8.3", ModelName: "CardioSyntax", Limit: 5})
		require.NoError(t, err)
		out.returned = len(returned)
		return out
	}

	for _, setting := range []string{"", "CardioSyntax=DeepCORO-SYNTAX"} {
		t.Setenv(entity.RetiredModelsVariable, setting)
		before := list()
		require.Len(t, before.statuses, 4)
		require.Equal(t, 2, before.statuses["8.1"].ExpectedModels)
		require.Zero(t, before.statuses["8.1"].HiddenModels)
		require.Equal(t, "hid-r3", *before.statuses["8.2"].RunID)
		require.Equal(t, listed{history: 2, exams: 3, executions: 5, launchers: 3, returned: 1},
			listed{history: before.history, exams: before.exams, executions: before.executions, launchers: before.launchers, returned: before.returned})
	}

	t.Setenv(entity.RetiredModelsVariable, "CardioSyntax=DeepCORO-SYNTAX:hidden")
	after := list()
	require.Len(t, after.statuses, 2, "an exam of the hidden model only is no exam read by a model, nor one still waited for")
	first := after.statuses["8.1"]
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, first.IngestionStatus)
	require.Equal(t, []int{1, 1, 0, 0, 1}, []int{first.ExpectedModels, first.CompletedModels, first.RunningModels, first.ActiveModels, first.HiddenModels})
	second := after.statuses["8.2"]
	require.Equal(t, "hid-r2", *second.RunID)
	require.Zero(t, second.HiddenModels)
	require.Equal(t, listed{history: 1, exams: 2, executions: 2, launchers: 2},
		listed{history: after.history, exams: after.exams, executions: after.executions, launchers: after.launchers, returned: after.returned})
}
