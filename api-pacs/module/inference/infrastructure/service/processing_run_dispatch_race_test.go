package service

import (
	"context"
	"errors"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/database/postgresql"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	"api-pacs/module/inference/infrastructure/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// callbackDuringDispatchRepository lets the model's own callback finish the
// execution right after the dispatch path has read it, once.
type callbackDuringDispatchRepository struct {
	domainRepository.InferenceProcessingRunRepositoryInterface
	callback func()
}

func (repository *callbackDuringDispatchRepository) SelectProcessingRunExecution(ctx context.Context, tenantID, runID, candidateID, modelName string) (entity.InferenceIngestionProcessingJob, error) {
	execution, err := repository.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(ctx, tenantID, runID, candidateID, modelName)
	if callback := repository.callback; callback != nil {
		repository.callback = nil
		callback()
	}
	return execution, err
}

// The callback of a fast model lands between the read and the write of the
// dispatch path. The dispatch used to write queued over completed: the run
// stayed TERMINAL, so nothing ever looked at the execution again.
func TestCallbackDuringDispatchIsNotOverwrittenAgainstPostgreSQL(t *testing.T) {
	databaseURL := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	database, err := sqlx.Connect("pgx", databaseURL)
	require.NoError(t, err)
	defer database.Close()
	const tenant = "race-tenant"
	cleanup := func() { _, _ = database.Exec(`DELETE FROM ingestion_jobs WHERE tenant_id = $1`, tenant) }
	clearRuns := func() { _, _ = database.Exec(`DELETE FROM ingestion_processing_runs WHERE tenant_id = $1`, tenant) }
	cleanup()
	clearRuns()
	defer clearRuns()
	defer cleanup()
	database.MustExec(`
		INSERT INTO ingestion_jobs (
			id, tenant_id, dicom_modality, container_id, model_id, model_name,
			model_version, modalities, stability_minutes, recent_window_minutes,
			missing_polls_threshold, schedule_start_timestamp, schedule_end_timestamp, status
		) VALUES ('race-job', $1, 'US', 'container', 'model', 'EchoModel', 'v1',
			ARRAY['US'], 1, 60, 3, now(), now(), 'RUNNING')`, tenant)
	database.MustExec(`
		INSERT INTO ingestion_candidates (
			id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status
		) VALUES ('race-cand', $1, 'race-job', '6.1', now(), now(), now(), 'RETRIEVED')`, tenant)
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('race-run', $1, '6.1', 1, 'AUTO', 'QUEUED')`, tenant)
	database.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status)
		VALUES ('race-execution', 'race-run', 'race-cand', $1, 'EchoModel', 'pending')`, tenant)

	handler := &postgresql.PostgreSQLDBHandler{Conn: database}
	runs := &repository.InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler}
	jobID, eventID := "study-job-1", "event-completed"
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: &repository.InferenceCommandRepository{PostgresSQLDBHandlerInterface: handler},
		InferenceProcessingRunRepositoryInterface: &callbackDuringDispatchRepository{
			InferenceProcessingRunRepositoryInterface: runs,
			callback: func() {
				result, applyErr := runs.ApplyProcessingRunExecutionTransition(context.Background(), repositoryTypes.ApplyInferenceIngestionProcessingTransition{
					TenantID: tenant, ProcessingRunID: "race-run", ExecutionID: "race-execution",
					CandidateID: "race-cand", ModelName: "EchoModel",
					Status:  entity.InferenceIngestionProcessingJobStatusCompleted,
					EventID: &eventID, StudyServiceJobID: &jobID,
				})
				require.NoError(t, applyErr)
				require.Equal(t, "applied", result.Outcome)
			},
		},
	}
	runID, executionID := "race-run", "race-execution"

	err = service.recordQueuedProcessingDispatch(
		context.Background(),
		entity.InferenceIngestionCandidate{ID: "race-cand", TenantID: tenant},
		entity.InferenceIngestionJob{ID: "race-job", ModelName: "EchoModel"},
		serviceTypes.DispatchStudyRequest{ProcessingRunID: &runID, ProcessingExecutionID: &executionID, Modality: "US"},
		serviceTypes.DispatchStudyResponse{JobID: jobID},
	)
	require.NoError(t, err)

	var phase, status string
	require.NoError(t, database.QueryRow(`
		SELECT runs.phase, jobs.status FROM ingestion_processing_runs runs
		JOIN ingestion_processing_jobs jobs ON jobs.processing_run_id = runs.id
		WHERE runs.id = 'race-run'`).Scan(&phase, &status))
	require.Equal(t, "TERMINAL", phase)
	require.Equal(t, "completed", status, "the result that arrived first stands")
}

// The same race without a database: whatever a callback, a cancellation or
// the expiry did first stands, for an accepted and for a failed dispatch.
func TestDispatchResultNeverReplacesAFinalState(t *testing.T) {
	runID, executionID := "run-1", "execution-1"
	for _, final := range []entity.InferenceIngestionProcessingJobStatus{
		entity.InferenceIngestionProcessingJobStatusCompleted,
		entity.InferenceIngestionProcessingJobStatusFailed,
		entity.InferenceIngestionProcessingJobStatusSkipped,
		entity.InferenceIngestionProcessingJobStatusCancelled,
	} {
		for _, accepted := range []bool{true, false} {
			runs := &processingRunCallbackRunRepository{
				processingRunAggregationRepository: &processingRunAggregationRepository{},
				selectedExecution: entity.InferenceIngestionProcessingJob{
					ID: executionID, ProcessingRunID: &runID, Status: entity.InferenceIngestionProcessingJobStatusPending,
				},
				beforeApply: func(repository *processingRunCallbackRunRepository) {
					repository.selectedExecution.Status = final
				},
			}
			service := &InferenceCommandService{InferenceProcessingRunRepositoryInterface: runs}
			candidate := entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"}
			job := entity.InferenceIngestionJob{ID: "job-1", ModelName: "EchoModel"}
			request := serviceTypes.DispatchStudyRequest{ProcessingRunID: &runID, ProcessingExecutionID: &executionID, Modality: "US"}
			if accepted {
				require.NoError(t, service.recordQueuedProcessingDispatch(
					context.Background(), candidate, job, request, serviceTypes.DispatchStudyResponse{JobID: "study-job-1"},
				), "a lost race is not an error")
			} else {
				service.recordFailedProcessingDispatchWithAttention(
					context.Background(), candidate, job, request, errors.New("connection reset"),
					entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
				)
			}
			require.Len(t, runs.transitions, 1)
			require.Equal(t, final, runs.selectedExecution.Status)
		}
	}
}
