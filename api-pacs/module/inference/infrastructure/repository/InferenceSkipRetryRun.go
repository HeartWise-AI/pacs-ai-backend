package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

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
// and the reconciler at once, opens one run. A job or a retried job that belongs
// to another tenant or candidate opens none, and the answer does not tell which.
func (repository *InferenceProcessingRunRepository) OpenSkipRetryRun(ctx context.Context, data types.OpenSkipRetryRun) (types.OpenSkipRetryRunResult, error) {
	if data.StudyServiceJobID == data.RetryOfJobID {
		return types.OpenSkipRetryRunResult{Reason: "it names itself as the retried job"}, nil
	}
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

// findSkipRetryRun returns the run that already holds the job: its own, or one
// whose dispatch study-service answered with this job. Its result is empty when
// there is none.
func findSkipRetryRun(ctx context.Context, tx *sqlx.Tx, runID string, data types.OpenSkipRetryRun) (types.OpenSkipRetryRunResult, error) {
	var holder struct {
		RunID *string `db:"run_id"`
		Own   bool    `db:"own"`
	}
	// Not limited to the tenant: run IDs are unique across tenants, and a job
	// of another tenant or candidate must not get a run here.
	err := tx.GetContext(ctx, &holder, `
		SELECT id AS run_id, tenant_id = $2 AND study_instance_uid = $3 AS own
		FROM ingestion_processing_runs WHERE id = $1
	`, runID, data.TenantID, data.StudyInstanceUID)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.GetContext(ctx, &holder, `
			SELECT jobs.processing_run_id AS run_id,
				jobs.tenant_id = $2 AND jobs.candidate_id = $3 AND jobs.processing_run_id IS NOT NULL AS own
			FROM ingestion_processing_jobs jobs
			LEFT JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
			WHERE jobs.study_service_job_id = $1
			ORDER BY own DESC, runs.run_number DESC NULLS LAST
			LIMIT 1
		`, data.StudyServiceJobID, data.TenantID, data.CandidateID)
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return types.OpenSkipRetryRunResult{}, nil
	case err != nil:
		return types.OpenSkipRetryRunResult{}, err
	case !holder.Own:
		return types.OpenSkipRetryRunResult{Reason: "the job is already known elsewhere"}, nil
	}
	return types.OpenSkipRetryRunResult{RunID: *holder.RunID}, nil
}

type retriedExecution struct {
	ModelName  string                                         `db:"model_name"`
	Status     entity.InferenceIngestionProcessingJobStatus   `db:"status"`
	Own        bool                                           `db:"own"`
	RunID      *string                                        `db:"run_id"`
	RunNumber  int                                            `db:"run_number"`
	RunTrigger *entity.InferenceIngestionProcessingRunTrigger `db:"run_trigger"`
}

// selectRetriedExecution returns the skipped execution the job runs again, or
// the reason why there is none. When the retried job was never reported here
// (study-service made it while it did not report retries, or its callbacks were
// lost), it is the last execution study-service had for the model.
func selectRetriedExecution(ctx context.Context, tx *sqlx.Tx, data types.OpenSkipRetryRun) (retriedExecution, types.OpenSkipRetryRunResult, error) {
	const columns = `
		SELECT jobs.model_name, jobs.status, jobs.tenant_id = $2 AND jobs.candidate_id = $3 AS own,
			runs.id AS run_id, COALESCE(runs.run_number, 0) AS run_number, runs.run_trigger
		FROM ingestion_processing_jobs jobs
		LEFT JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE `
	var retried retriedExecution
	reported := true
	err := tx.GetContext(ctx, &retried, columns+`jobs.study_service_job_id = $1
		ORDER BY own DESC, runs.run_number DESC NULLS LAST, jobs.id
		LIMIT 1
	`, data.RetryOfJobID, data.TenantID, data.CandidateID)
	if errors.Is(err, sql.ErrNoRows) {
		reported = false
		err = tx.GetContext(ctx, &retried, columns+`jobs.candidate_id = $3 AND jobs.tenant_id = $2 AND jobs.model_name = $1
			AND jobs.study_service_job_id IS NOT NULL
			ORDER BY runs.run_number DESC NULLS LAST, jobs.updated_at DESC, jobs.id
			LIMIT 1
		`, data.ModelName, data.TenantID, data.CandidateID)
	}
	ignored := func(reason string) (retriedExecution, types.OpenSkipRetryRunResult, error) {
		return retriedExecution{}, types.OpenSkipRetryRunResult{Reason: reason}, nil
	}
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && !retried.Own:
		return ignored("the retried job is unknown")
	case err != nil:
		return retriedExecution{}, types.OpenSkipRetryRunResult{}, err
	case reported && !retried.Status.IsTerminal():
		return retriedExecution{}, types.OpenSkipRetryRunResult{
			NotYet: true, Reason: "the retried execution is still " + string(retried.Status),
		}, nil
	case retried.Status != entity.InferenceIngestionProcessingJobStatusSkipped:
		return ignored("the retried execution is " + string(retried.Status))
	}

	// Of a chain of retries only the last one counts. One that is reported after
	// its successor would otherwise become the study's latest run.
	var superseded bool
	err = tx.GetContext(ctx, &superseded, `
		SELECT EXISTS (
			SELECT 1 FROM ingestion_processing_jobs jobs
			JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
			WHERE jobs.candidate_id = $1 AND jobs.model_name = $2
			  AND runs.id LIKE 'skip-retry-%' AND runs.run_number > $3)
	`, data.CandidateID, retried.ModelName, retried.RunNumber)
	if err != nil {
		return retriedExecution{}, types.OpenSkipRetryRunResult{}, err
	}
	if superseded {
		return ignored("a later retry has a run already")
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

// ListStoredProcessingRunIDs returns those of runIDs that exist for the tenant.
func (repository *InferenceProcessingRunRepository) ListStoredProcessingRunIDs(_ context.Context, tenantID string, runIDs []string) ([]string, error) {
	stored := make([]string, 0)
	if len(runIDs) == 0 {
		return stored, nil
	}
	err := repository.PostgresSQLDBHandlerInterface.Query(`
		SELECT id FROM ingestion_processing_runs WHERE tenant_id = :tenant_id AND id = ANY(:run_ids)
	`, map[string]interface{}{"tenant_id": tenantID, "run_ids": pq.Array(runIDs)}, &stored)
	return stored, processingRunError(err)
}
