package repository

import (
	"context"
	"database/sql"
	"errors"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// maximumProcessingRunIDLength is the size of ingestion_processing_runs.id.
const maximumProcessingRunIDLength = 50

// OpenSkipRetryRun opens the run of a study-service job that runs a skipped
// execution again. The skipped execution is final and is not touched. The run is
// an automatic one without a requester, whoever asked for the skipped run:
// nobody asked for this one, so it uses nobody's quota. It keeps the origin of
// an automatic run. Its one execution is bound to the job from the start.
//
// The run ID derives from the job ID, so a job reported twice, or by a callback
// and the reconciler at once, opens one run.
func (repository *InferenceProcessingRunRepository) OpenSkipRetryRun(ctx context.Context, data types.OpenSkipRetryRun) (types.OpenSkipRetryRunResult, error) {
	runID := entity.SkipRetryRunID(data.StudyServiceJobID)
	if len(runID) > maximumProcessingRunIDLength {
		return types.OpenSkipRetryRunResult{Reason: "its job ID is too long"}, nil
	}
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	defer tx.Rollback()

	lockKey := processingRunStudyLockKey(data.TenantID, data.StudyInstanceUID)
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockKey); err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}

	var known bool
	if err = tx.GetContext(ctx, &known, `
		SELECT EXISTS (SELECT 1 FROM ingestion_processing_runs WHERE id = $1 AND tenant_id = $2)
	`, runID, data.TenantID); err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	if known {
		return types.OpenSkipRetryRunResult{RunID: runID}, nil
	}

	// The execution of the skipped job; when an earlier retry was never reported
	// here, the last execution of the model.
	var skipped struct {
		ModelName  string                                         `db:"model_name"`
		Status     entity.InferenceIngestionProcessingJobStatus   `db:"status"`
		RunID      *string                                        `db:"run_id"`
		RunTrigger *entity.InferenceIngestionProcessingRunTrigger `db:"run_trigger"`
	}
	err = tx.GetContext(ctx, &skipped, `
		SELECT jobs.model_name, jobs.status, runs.id AS run_id, runs.run_trigger
		FROM ingestion_processing_jobs jobs
		LEFT JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE jobs.candidate_id = $1 AND jobs.tenant_id = $2
		  AND (jobs.study_service_job_id = $3 OR jobs.model_name = $4)
		ORDER BY (jobs.study_service_job_id = $3) IS TRUE DESC, runs.run_number DESC NULLS LAST
		LIMIT 1
	`, data.CandidateID, data.TenantID, data.RetryOfJobID, data.ModelName)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return types.OpenSkipRetryRunResult{Reason: "the retried job is unknown"}, nil
	case err != nil:
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	case !skipped.Status.IsTerminal():
		return types.OpenSkipRetryRunResult{NotYet: true, Reason: "the retried execution is still " + string(skipped.Status)}, nil
	case skipped.Status != entity.InferenceIngestionProcessingJobStatusSkipped:
		return types.OpenSkipRetryRunResult{Reason: "the retried execution is " + string(skipped.Status)}, nil
	}

	var runNumber int
	if err = tx.GetContext(ctx, &runNumber, `
		SELECT COALESCE(MAX(run_number), 0) + 1 FROM ingestion_processing_runs
		WHERE tenant_id = $1 AND study_instance_uid = $2
	`, data.TenantID, data.StudyInstanceUID); err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, runID, data.TenantID, data.StudyInstanceUID, runNumber,
		entity.InferenceIngestionProcessingRunTriggerAuto, entity.InferenceIngestionProcessingRunPhaseQueued); err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	// Before the execution: the AI usage log trigger reads the origin when the
	// execution is inserted.
	if skipped.RunID != nil && !skipped.RunTrigger.IsUserRequested() {
		if _, err = tx.ExecContext(ctx, `
			INSERT INTO ingestion_processing_run_origins (run_id, origin)
			SELECT CAST($1 AS varchar), origin FROM ingestion_processing_run_origins WHERE run_id = $2
		`, runID, *skipped.RunID); err != nil {
			return types.OpenSkipRetryRunResult{}, processingRunError(err)
		}
	}
	// Pending: the event that reported the job then takes the normal transition.
	// The version is that of the job, which may be newer than the skipped one.
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO ingestion_processing_jobs (
			id, processing_run_id, candidate_id, tenant_id, model_name, status, study_service_job_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, data.ExecutionID, runID, data.CandidateID, data.TenantID, skipped.ModelName,
		entity.InferenceIngestionProcessingJobStatusPending, data.StudyServiceJobID); err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	if err = tx.Commit(); err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	return types.OpenSkipRetryRunResult{RunID: runID, Created: true}, nil
}
