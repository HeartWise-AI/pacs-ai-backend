package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jmoiron/sqlx"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// OpenSkipRetryRun opens the run of a study-service job that runs a skipped
// execution again. The skipped execution is final and is not touched. The run is
// an automatic one without a requester, whoever asked for the skipped run:
// nobody asked for this one, so it uses nobody's quota. It keeps the origin of
// an automatic run. Its one execution is bound to the job from the start.
//
// The run ID derives from the tenant and the job, so a job reported twice, or by
// a callback and the reconciler at once, opens one run. Jobs are looked up among
// the executions of the candidate only: one that belongs to another candidate or
// tenant is unknown here, like one that never existed.
func (repository *InferenceProcessingRunRepository) OpenSkipRetryRun(ctx context.Context, data types.OpenSkipRetryRun) (types.OpenSkipRetryRunResult, error) {
	if data.StudyServiceJobID == data.RetryOfJobID {
		return types.OpenSkipRetryRunResult{Reason: "it names itself as the retried job"}, nil
	}
	runID := entity.SkipRetryRunID(data.TenantID, data.StudyServiceJobID)
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	defer tx.Rollback()

	lockKey := processingRunStudyLockKey(data.TenantID, data.StudyInstanceUID)
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockKey); err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}

	result, err := findSkipRetryRun(ctx, tx, runID, data)
	if err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	if result.RunID != "" || result.Reason != "" {
		return result, nil
	}
	skipped, result, err := selectRetriedExecution(ctx, tx, data)
	if err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	if result.Reason != "" {
		return result, nil
	}

	var runNumber int
	if err = tx.GetContext(ctx, &runNumber, `
		SELECT COALESCE(MAX(run_number), 0) + 1 FROM ingestion_processing_runs
		WHERE tenant_id = $1 AND study_instance_uid = $2
	`, data.TenantID, data.StudyInstanceUID); err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	inserted, err := tx.ExecContext(ctx, `
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (id) DO NOTHING
	`, runID, data.TenantID, data.StudyInstanceUID, runNumber,
		entity.InferenceIngestionProcessingRunTriggerAuto, entity.InferenceIngestionProcessingRunPhaseQueued)
	if err != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(err)
	}
	if rows, rowsErr := inserted.RowsAffected(); rowsErr != nil {
		return types.OpenSkipRetryRunResult{}, processingRunError(rowsErr)
	} else if rows == 0 {
		// The study lock does not cover another study of the tenant, for which
		// the same job was reported at the same time.
		result, err = findSkipRetryRun(ctx, tx, runID, data)
		return result, processingRunError(err)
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

// findSkipRetryRun returns the run that already holds the job for the candidate:
// its own, or one whose dispatch study-service answered with this job. Its
// result is empty when there is none.
func findSkipRetryRun(ctx context.Context, tx *sqlx.Tx, runID string, data types.OpenSkipRetryRun) (types.OpenSkipRetryRunResult, error) {
	var holder string
	err := tx.GetContext(ctx, &holder, `
		SELECT runs.id FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id AND runs.tenant_id = jobs.tenant_id
		WHERE jobs.candidate_id = $1 AND jobs.tenant_id = $2 AND jobs.study_service_job_id = $3
		ORDER BY runs.id = $4 DESC, runs.run_number DESC
		LIMIT 1
	`, data.CandidateID, data.TenantID, data.StudyServiceJobID, runID)
	if err == nil {
		return types.OpenSkipRetryRunResult{RunID: holder}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return types.OpenSkipRetryRunResult{}, err
	}
	var elsewhere bool
	if err = tx.GetContext(ctx, &elsewhere, `
		SELECT EXISTS (SELECT 1 FROM ingestion_processing_runs WHERE id = $1 AND tenant_id = $2)
	`, runID, data.TenantID); err != nil {
		return types.OpenSkipRetryRunResult{}, err
	}
	if elsewhere {
		return types.OpenSkipRetryRunResult{Reason: "the job has a run for another candidate"}, nil
	}
	return types.OpenSkipRetryRunResult{}, nil
}

type retriedExecution struct {
	ModelName  string                                         `db:"model_name"`
	Status     entity.InferenceIngestionProcessingJobStatus   `db:"status"`
	RunID      *string                                        `db:"run_id"`
	RunNumber  int                                            `db:"run_number"`
	RunTrigger *entity.InferenceIngestionProcessingRunTrigger `db:"run_trigger"`
	// OnAPart: it was sent on a part of its exam (exam_coverage_sql.go).
	OnAPart bool `db:"on_a_part"`
}

// selectRetriedExecution returns the skipped execution the job runs again, or
// the reason why there is none.
func selectRetriedExecution(ctx context.Context, tx *sqlx.Tx, data types.OpenSkipRetryRun) (retriedExecution, types.OpenSkipRetryRunResult, error) {
	var retried retriedExecution
	err := tx.GetContext(ctx, &retried, `
		SELECT jobs.model_name, jobs.status,
			runs.id AS run_id, COALESCE(runs.run_number, 0) AS run_number, runs.run_trigger,
			COALESCE(`+provisionalExecutionSQL("runs", "jobs")+`, FALSE) AS on_a_part
		FROM ingestion_processing_jobs jobs
		LEFT JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE jobs.candidate_id = $1 AND jobs.tenant_id = $2 AND jobs.study_service_job_id = $3
		ORDER BY runs.run_number DESC NULLS LAST, jobs.id
		LIMIT 1
	`, data.CandidateID, data.TenantID, data.RetryOfJobID)
	ignored := func(reason string) (retriedExecution, types.OpenSkipRetryRunResult, error) {
		return retriedExecution{}, types.OpenSkipRetryRunResult{Reason: reason}, nil
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ignored("the retried job is unknown")
	case err != nil:
		return retriedExecution{}, types.OpenSkipRetryRunResult{}, err
	case !retried.Status.IsTerminal():
		return retriedExecution{}, types.OpenSkipRetryRunResult{
			NotYet: true, Reason: "the retried execution is still " + string(retried.Status),
		}, nil
	case retried.Status != entity.InferenceIngestionProcessingJobStatusSkipped:
		return ignored("the retried execution is " + string(retried.Status))
	case retried.OnAPart:
		// The run opened here says nothing of the exam, and so reads as one
		// on the whole of it: never for a job on a part of it.
		return ignored("the retried execution is on a part of the exam")
	}

	// The new run gets the highest run number of the study, and so becomes its
	// state on every screen. A retry that becomes known late must not take that
	// place from a run started after it, nor from a later run that gave the model
	// a result, computes it, or retries it.
	var superseded bool
	err = tx.GetContext(ctx, &superseded, `
		SELECT EXISTS (
			SELECT 1 FROM ingestion_processing_runs runs
			WHERE runs.tenant_id = $1 AND runs.study_instance_uid = $2 AND runs.run_number > $3
			  AND NOT EXISTS (
			    SELECT 1 FROM ingestion_processing_jobs part
			    WHERE part.processing_run_id = runs.id AND `+provisionalExecutionSQL("runs", "part")+`)
			  AND ((runs.id NOT LIKE 'skip-retry-%' AND ($4::timestamptz IS NULL OR runs.created_at >= $4::timestamptz))
			    OR EXISTS (
			      SELECT 1 FROM ingestion_processing_jobs jobs
			      WHERE jobs.processing_run_id = runs.id AND jobs.candidate_id = $5 AND jobs.model_name = $6
			        AND (runs.id LIKE 'skip-retry-%' OR jobs.status NOT IN ('skipped', 'failed', 'cancelled')))))
	`, data.TenantID, data.StudyInstanceUID, retried.RunNumber, data.JobCreatedAt, data.CandidateID, retried.ModelName)
	if err != nil {
		return retriedExecution{}, types.OpenSkipRetryRunResult{}, err
	}
	if superseded {
		return ignored("a newer run exists")
	}
	return retried, types.OpenSkipRetryRunResult{}, nil
}

// ListIngestionTenants returns the tenants that have an ingestion job. Every
// candidate, and so every retry of a skipped job, belongs to one of them.
func (repository *InferenceProcessingRunRepository) ListIngestionTenants(context.Context) ([]string, error) {
	tenants := make([]string, 0)
	err := repository.PostgresSQLDBHandlerInterface.Query(
		`SELECT DISTINCT tenant_id FROM ingestion_jobs ORDER BY tenant_id`, map[string]interface{}{}, &tenants)
	return tenants, processingRunError(err)
}
