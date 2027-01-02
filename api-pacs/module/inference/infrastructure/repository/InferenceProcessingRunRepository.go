package repository

import (
	orthancProvider "api-pacs/infrastructures/providers/api/orthanc"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// InferenceProcessingRunRepository persists processing runs and their executions.
type InferenceProcessingRunRepository struct {
	postgresqlTypes.PostgresSQLDBHandlerInterface
}

// processingRunStudyLockKey returns a collision-resistant, PostgreSQL-safe
// representation of the tenant/study pair. PostgreSQL text values cannot
// contain NUL bytes, so a NUL separator must not be used for advisory locks.
func processingRunStudyLockKey(tenantID, studyInstanceUID string) string {
	return fmt.Sprintf("%d:%s%s", len(tenantID), tenantID, studyInstanceUID)
}

func processingRunError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New(apiError.MissingRecord)
	}
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) && postgresError.Code == "23505" {
		return errors.New(apiError.DuplicateRecord)
	}
	log.Println(err)
	return errors.New(apiError.DatabaseError)
}

// ApplyProcessingRunExecutionTransition is the one way to change the status of
// a stored execution. Every event (callback, cancellation, orphan close, skip,
// dispatch accepted or failed) goes through it: it locks the run and the
// execution, checks the transition against the state read under that lock,
// writes it, and recalculates the run in the same transaction. Only the expiry
// of automatic runs, which moves several executions at once, opens its own
// transaction; it uses the same writeExecutionTransition and
// writeProcessingRunAggregate.
//
// An execution without a processing run (written before runs existed) is
// addressed with an empty ProcessingRunID; it has no run to recalculate.
func (repository *InferenceProcessingRunRepository) ApplyProcessingRunExecutionTransition(
	ctx context.Context,
	data types.ApplyInferenceIngestionProcessingTransition,
) (types.ApplyInferenceIngestionProcessingTransitionResult, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return types.ApplyInferenceIngestionProcessingTransitionResult{}, processingRunError(err)
	}
	defer tx.Rollback()

	var run entity.InferenceIngestionProcessingRun
	var execution entity.InferenceIngestionProcessingJob
	runless := strings.TrimSpace(data.ProcessingRunID) == ""
	if runless {
		err = tx.GetContext(ctx, &execution, `
			SELECT * FROM ingestion_processing_jobs
			WHERE id = $1 AND processing_run_id IS NULL AND candidate_id = $2
			  AND tenant_id = $3 AND model_name = $4
			FOR UPDATE
		`, data.ExecutionID, data.CandidateID, data.TenantID, data.ModelName)
	} else {
		if err = tx.GetContext(ctx, &run, `
			SELECT * FROM ingestion_processing_runs
			WHERE id = $1 AND tenant_id = $2
			FOR UPDATE
		`, data.ProcessingRunID, data.TenantID); err != nil {
			return types.ApplyInferenceIngestionProcessingTransitionResult{}, processingRunError(err)
		}
		err = tx.GetContext(ctx, &execution, `
			SELECT * FROM ingestion_processing_jobs
			WHERE id = $1 AND processing_run_id = $2 AND candidate_id = $3
			  AND tenant_id = $4 AND model_name = $5
			FOR UPDATE
		`, data.ExecutionID, data.ProcessingRunID, data.CandidateID, data.TenantID, data.ModelName)
	}
	if err != nil {
		return types.ApplyInferenceIngestionProcessingTransitionResult{}, processingRunError(err)
	}

	if outcome := unappliedTransitionOutcome(run, execution, data); outcome != "" {
		return types.ApplyInferenceIngestionProcessingTransitionResult{
			Outcome: outcome, Execution: execution, Run: run,
		}, nil
	}

	outcome := types.ProcessingTransitionOutcomeApplied
	if data.EventID == nil && data.EventSequence == nil && execution.Status == data.Status {
		// Only a replay that supplies the missing job ID gets this far.
		outcome = types.ProcessingTransitionOutcomeReplayed
	}
	if err = writeExecutionTransition(ctx, tx, &execution, data); err != nil {
		return types.ApplyInferenceIngestionProcessingTransitionResult{}, processingRunError(err)
	}

	var counts entity.InferenceIngestionProcessingRunExecutionCounts
	if !runless {
		executions := make([]entity.InferenceIngestionProcessingJob, 0)
		if err = tx.SelectContext(ctx, &executions, `
			SELECT * FROM ingestion_processing_jobs
			WHERE processing_run_id = $1
			ORDER BY created_at ASC, id ASC
		`, data.ProcessingRunID); err != nil {
			return types.ApplyInferenceIngestionProcessingTransitionResult{}, processingRunError(err)
		}
		if data.CancelledByUserID != "" && data.Status == entity.InferenceIngestionProcessingJobStatusCancelled {
			if err = tx.GetContext(ctx, &run, `
				UPDATE ingestion_processing_runs SET
					cancelled_by_user_id = COALESCE(cancelled_by_user_id, $1),
					cancelled_at = COALESCE(cancelled_at, $2)
				WHERE id = $3 AND tenant_id = $4
				RETURNING *
			`, data.CancelledByUserID, execution.CompletedAt, run.ID, run.TenantID); err != nil {
				return types.ApplyInferenceIngestionProcessingTransitionResult{}, processingRunError(err)
			}
			run.DropAttentionResolvedByCancellation(executions)
		}
		run.AttentionReasons = append(run.AttentionReasons, data.AttentionReasonsToAdd...)
		if counts, err = writeProcessingRunAggregate(ctx, tx, &run, executions); err != nil {
			return types.ApplyInferenceIngestionProcessingTransitionResult{}, processingRunError(err)
		}
	}

	if err = tx.Commit(); err != nil {
		return types.ApplyInferenceIngestionProcessingTransitionResult{}, processingRunError(err)
	}
	return types.ApplyInferenceIngestionProcessingTransitionResult{
		Outcome: outcome, Changed: true, Execution: execution, Run: run, Counts: counts,
	}, nil
}

// unappliedTransitionOutcome checks an event against the locked run and execution and
// returns why it must not be written, or "".
func unappliedTransitionOutcome(
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	data types.ApplyInferenceIngestionProcessingTransition,
) string {
	switch {
	case data.EventID != nil && execution.LastEventID != nil && *data.EventID == *execution.LastEventID:
		return types.ProcessingTransitionOutcomeReplayed
	case data.EventSequence != nil && execution.LastEventSequence != nil && *data.EventSequence <= *execution.LastEventSequence,
		!execution.Status.CanTransitionTo(data.Status),
		data.ExpectedStatus != nil && execution.Status != *data.ExpectedStatus,
		data.OnlyIfCancellableBeforeCompute && !execution.IsCancellableBeforeCompute(entity.ProcessingRunExecutionStudyServiceJobMissing(run.AttentionReasons, execution)):
		return types.ProcessingTransitionOutcomeIgnored
	case execution.Status != data.Status:
		return ""
	case execution.Status.IsTerminal():
		// Final: a second event cannot replace the reason or the message.
		return types.ProcessingTransitionOutcomeReplayed
	case data.EventID == nil && data.EventSequence == nil &&
		(data.StudyServiceJobID == nil || execution.HasStudyServiceJob()):
		// Nothing new, so neither the run is written nor its viewers told. A
		// dispatch acknowledged after its own queued callback still supplies
		// the job ID when that callback did not.
		return types.ProcessingTransitionOutcomeReplayed
	}
	return ""
}

// writeExecutionTransition is the only statement that writes the status of a
// stored execution. The caller holds the row lock under which execution was
// read. A terminal status always gets a completion time.
func writeExecutionTransition(
	ctx context.Context,
	tx *sqlx.Tx,
	execution *entity.InferenceIngestionProcessingJob,
	data types.ApplyInferenceIngestionProcessingTransition,
) error {
	if execution.Status.IsTerminal() || !execution.Status.CanTransitionTo(data.Status) {
		return fmt.Errorf("execution %s cannot go from %s to %s", execution.ID, execution.Status, data.Status)
	}
	completedAt := data.CompletedAt
	if data.Status.IsTerminal() && completedAt == nil && execution.CompletedAt == nil {
		now := time.Now().UTC()
		completedAt = &now
	}
	var skipReasonCode interface{}
	var skipReasonMessage interface{}
	if data.SkipReason != nil {
		skipReasonCode = data.SkipReason.Code
		if data.SkipReason.Message != nil {
			skipReasonMessage = *data.SkipReason.Message
		}
	}
	return tx.GetContext(ctx, execution, `
		UPDATE ingestion_processing_jobs SET
			status = $1,
			model_version = COALESCE($2, model_version),
			modality = COALESCE($3, modality),
			study_service_job_id = COALESCE($4, study_service_job_id),
			error_message = $5,
			skip_reason_code = $6,
			skip_reason_message = $7,
			last_event_id = COALESCE($8, last_event_id),
			last_event_sequence = COALESCE($9, last_event_sequence),
			started_at = COALESCE($10, started_at),
			completed_at = COALESCE($11, completed_at)
		WHERE id = $12
		RETURNING *
	`, data.Status, data.ModelVersion, data.Modality, data.StudyServiceJobID,
		data.ErrorMessage, skipReasonCode, skipReasonMessage, data.EventID,
		data.EventSequence, data.StartedAt, completedAt, execution.ID)
}

// writeProcessingRunAggregate recalculates a locked run from its executions.
func writeProcessingRunAggregate(
	ctx context.Context,
	tx *sqlx.Tx,
	run *entity.InferenceIngestionProcessingRun,
	executions []entity.InferenceIngestionProcessingJob,
) (entity.InferenceIngestionProcessingRunExecutionCounts, error) {
	aggregate := entity.AggregateInferenceIngestionProcessingRun(
		entity.InferenceIngestionProcessingRunAggregationInput{Run: *run, Executions: executions},
	)
	return aggregate.Counts, tx.GetContext(ctx, run, `
		UPDATE ingestion_processing_runs SET
			phase = $1, outcome = $2,
			attention_required = $3, attention_reasons = $4,
			started_at = $5, completed_at = $6, version = version + 1
		WHERE id = $7 AND tenant_id = $8
		RETURNING *
	`, aggregate.Phase, aggregate.Outcome, aggregate.AttentionRequired,
		aggregate.AttentionReasons, aggregate.StartedAt, aggregate.CompletedAt,
		run.ID, run.TenantID)
}

// CreateProcessingRun atomically allocates the next study-local run number and inserts the run.
func (repository *InferenceProcessingRunRepository) CreateProcessingRun(ctx context.Context, data types.CreateInferenceIngestionProcessingRun) (entity.InferenceIngestionProcessingRun, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return entity.InferenceIngestionProcessingRun{}, processingRunError(err)
	}
	defer tx.Rollback()

	lockKey := processingRunStudyLockKey(data.TenantID, data.StudyInstanceUID)
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockKey); err != nil {
		return entity.InferenceIngestionProcessingRun{}, processingRunError(err)
	}

	var runNumber int
	err = tx.GetContext(ctx, &runNumber, `
		SELECT COALESCE(MAX(run_number), 0) + 1
		FROM ingestion_processing_runs
		WHERE tenant_id = $1 AND study_instance_uid = $2
	`, data.TenantID, data.StudyInstanceUID)
	if err != nil {
		return entity.InferenceIngestionProcessingRun{}, processingRunError(err)
	}

	var run entity.InferenceIngestionProcessingRun
	err = tx.GetContext(ctx, &run, `
		INSERT INTO ingestion_processing_runs (
			id, tenant_id, study_instance_uid, run_number, run_trigger, phase, requested_by_user_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING *
	`, data.ID, data.TenantID, data.StudyInstanceUID, runNumber, data.RunTrigger, data.Phase, data.RequestedByUserID)
	if err != nil {
		return entity.InferenceIngestionProcessingRun{}, processingRunError(err)
	}

	if err = tx.Commit(); err != nil {
		return entity.InferenceIngestionProcessingRun{}, processingRunError(err)
	}
	return run, nil
}

// ListLegacyProcessingRunBackfillRows returns a minimal, deterministic and
// read-only projection of executions that do not yet belong to a run.
func (repository *InferenceProcessingRunRepository) ListLegacyProcessingRunBackfillRows(_ context.Context) ([]types.LegacyProcessingRunBackfillRow, error) {
	rows := make([]types.LegacyProcessingRunBackfillRow, 0)
	err := repository.PostgresSQLDBHandlerInterface.Query(`
		SELECT
			jobs.id AS execution_id,
			jobs.candidate_id,
			jobs.tenant_id AS execution_tenant_id,
			candidates.tenant_id AS candidate_tenant_id,
			candidates.study_instance_uid,
			jobs.model_name,
			jobs.status,
			EXISTS (
				SELECT 1
				FROM ingestion_processing_runs runs
				WHERE runs.tenant_id = jobs.tenant_id
					AND runs.study_instance_uid = candidates.study_instance_uid
			) AS existing_run
		FROM ingestion_processing_jobs jobs
		JOIN ingestion_candidates candidates ON candidates.id = jobs.candidate_id
		WHERE jobs.processing_run_id IS NULL
		ORDER BY jobs.tenant_id, candidates.study_instance_uid, jobs.model_name, jobs.created_at, jobs.id
	`, map[string]interface{}{}, &rows)
	if err != nil {
		return nil, processingRunError(err)
	}
	return rows, nil
}

// LoadLegacyProcessingRunVerificationSnapshot observes the complete proof from
// one repeatable-read, read-only transaction so concurrent callbacks cannot
// create a mixed-time verification result.
func (repository *InferenceProcessingRunRepository) LoadLegacyProcessingRunVerificationSnapshot(ctx context.Context) (types.LegacyProcessingRunVerificationSnapshot, error) {
	snapshot := types.LegacyProcessingRunVerificationSnapshot{
		Runs:       make([]entity.InferenceIngestionProcessingRun, 0),
		Executions: make([]types.LegacyProcessingRunVerificationExecution, 0),
		Orphans:    make([]types.LegacyProcessingRunBackfillRow, 0),
	}
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return snapshot, processingRunError(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return snapshot, processingRunError(err)
	}
	if err = tx.SelectContext(ctx, &snapshot.Runs, `
		SELECT * FROM ingestion_processing_runs
		WHERE run_trigger = $1
		ORDER BY tenant_id, study_instance_uid, id
	`, entity.InferenceIngestionProcessingRunTriggerLegacyImport); err != nil {
		return snapshot, processingRunError(err)
	}
	if err = tx.SelectContext(ctx, &snapshot.Executions, `
		SELECT jobs.*,
			candidates.tenant_id AS candidate_tenant_id,
			candidates.study_instance_uid AS candidate_study_instance_uid
		FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		JOIN ingestion_candidates candidates ON candidates.id = jobs.candidate_id
		WHERE runs.run_trigger = $1
		ORDER BY jobs.processing_run_id, jobs.model_name, jobs.created_at, jobs.id
	`, entity.InferenceIngestionProcessingRunTriggerLegacyImport); err != nil {
		return snapshot, processingRunError(err)
	}
	if err = tx.SelectContext(ctx, &snapshot.Orphans, `
		SELECT jobs.id AS execution_id, jobs.candidate_id,
			jobs.tenant_id AS execution_tenant_id,
			candidates.tenant_id AS candidate_tenant_id,
			candidates.study_instance_uid, jobs.model_name, jobs.status,
			EXISTS (
				SELECT 1 FROM ingestion_processing_runs runs
				WHERE runs.tenant_id = jobs.tenant_id
					AND runs.study_instance_uid = candidates.study_instance_uid
			) AS existing_run
		FROM ingestion_processing_jobs jobs
		JOIN ingestion_candidates candidates ON candidates.id = jobs.candidate_id
		WHERE jobs.processing_run_id IS NULL
		ORDER BY jobs.tenant_id, candidates.study_instance_uid, jobs.model_name, jobs.created_at, jobs.id
	`); err != nil {
		return snapshot, processingRunError(err)
	}
	if err = tx.Commit(); err != nil {
		return snapshot, processingRunError(err)
	}
	return snapshot, nil
}

// ImportLegacyProcessingRun serializes one logical study with normal run
// creation, revalidates the orphan execution plan, and commits the run plus all
// links as one transaction.
func (repository *InferenceProcessingRunRepository) ImportLegacyProcessingRun(
	ctx context.Context,
	data types.ImportLegacyProcessingRun,
) (types.ImportLegacyProcessingRunResult, error) {
	runID := strings.TrimSpace(data.RunID)
	tenantID := strings.TrimSpace(data.TenantID)
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	if runID == "" || tenantID == "" || studyInstanceUID == "" || data.ExpectedExecutions <= 0 {
		return types.ImportLegacyProcessingRunResult{}, errors.New(apiError.InvalidPayload)
	}

	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(err)
	}
	defer tx.Rollback()

	lockKey := processingRunStudyLockKey(tenantID, studyInstanceUID)
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockKey); err != nil {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(err)
	}

	var existingRun bool
	if err = tx.GetContext(ctx, &existingRun, `
		SELECT EXISTS (
			SELECT 1 FROM ingestion_processing_runs
			WHERE tenant_id = $1 AND study_instance_uid = $2
		)
	`, tenantID, studyInstanceUID); err != nil {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(err)
	}
	if existingRun {
		return types.ImportLegacyProcessingRunResult{}, errors.New(apiError.DuplicateRecord)
	}

	executions := make([]entity.InferenceIngestionProcessingJob, 0)
	if err = tx.SelectContext(ctx, &executions, `
		SELECT jobs.*
		FROM ingestion_processing_jobs jobs
		JOIN ingestion_candidates candidates ON candidates.id = jobs.candidate_id
		WHERE candidates.tenant_id = $1
			AND candidates.study_instance_uid = $2
			AND jobs.processing_run_id IS NULL
		ORDER BY jobs.model_name, jobs.created_at, jobs.id
		FOR UPDATE OF jobs
	`, tenantID, studyInstanceUID); err != nil {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(err)
	}
	if len(executions) == 0 {
		return types.ImportLegacyProcessingRunResult{}, errors.New(apiError.MissingRecord)
	}
	if len(executions) != data.ExpectedExecutions {
		return types.ImportLegacyProcessingRunResult{}, errors.New(apiError.InvalidPayload)
	}
	if err = validateLegacyProcessingRunExecutions(tenantID, executions); err != nil {
		return types.ImportLegacyProcessingRunResult{}, err
	}

	createdAt, updatedAt := legacyProcessingRunEvidenceWindow(executions)
	seedRun := entity.InferenceIngestionProcessingRun{
		ID: runID, TenantID: tenantID, StudyInstanceUID: studyInstanceUID,
		RunNumber: 1, RunTrigger: entity.InferenceIngestionProcessingRunTriggerLegacyImport,
		Phase:   entity.InferenceIngestionProcessingRunPhaseQueued,
		Version: 0, CreatedAt: createdAt, UpdatedAt: updatedAt,
	}
	aggregate := entity.AggregateInferenceIngestionProcessingRun(entity.InferenceIngestionProcessingRunAggregationInput{
		Run: seedRun, Executions: executions, WholeRunCancelled: legacyExecutionsAllCancelled(executions),
	})

	var run entity.InferenceIngestionProcessingRun
	if err = tx.GetContext(ctx, &run, `
		INSERT INTO ingestion_processing_runs (
			id, tenant_id, study_instance_uid, run_number, run_trigger,
			phase, outcome, attention_required, attention_reasons, version,
			started_at, completed_at, created_at, updated_at
		) VALUES ($1, $2, $3, 1, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING *
	`, runID, tenantID, studyInstanceUID, entity.InferenceIngestionProcessingRunTriggerLegacyImport,
		aggregate.Phase, aggregate.Outcome, aggregate.AttentionRequired, aggregate.AttentionReasons,
		aggregate.NextVersion, aggregate.StartedAt, aggregate.CompletedAt, createdAt, updatedAt); err != nil {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(err)
	}

	executionIDs := make([]string, 0, len(executions))
	for _, execution := range executions {
		executionIDs = append(executionIDs, execution.ID)
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE ingestion_processing_jobs
		SET processing_run_id = $1
		WHERE id = ANY($2) AND processing_run_id IS NULL
	`, run.ID, pq.Array(executionIDs))
	if err != nil {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(err)
	}
	linked, err := result.RowsAffected()
	if err != nil {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(err)
	}
	if linked != int64(len(executions)) {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(fmt.Errorf(
			"legacy processing-run link count mismatch: expected %d, linked %d", len(executions), linked,
		))
	}

	var persistedLinks int
	if err = tx.GetContext(ctx, &persistedLinks, `
		SELECT COUNT(*) FROM ingestion_processing_jobs WHERE processing_run_id = $1
	`, run.ID); err != nil {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(err)
	}
	if persistedLinks != len(executions) {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(fmt.Errorf(
			"legacy processing-run verification mismatch: expected %d, persisted %d", len(executions), persistedLinks,
		))
	}

	if err = tx.Commit(); err != nil {
		return types.ImportLegacyProcessingRunResult{}, processingRunError(err)
	}
	return types.ImportLegacyProcessingRunResult{
		Run: run, Counts: aggregate.Counts, LinkedExecutions: persistedLinks,
	}, nil
}

// RollbackLegacyProcessingRun preserves every processing execution by
// unlinking the exact approved set before deleting its LEGACY_IMPORT run.
func (repository *InferenceProcessingRunRepository) RollbackLegacyProcessingRun(
	ctx context.Context,
	data types.RollbackLegacyProcessingRun,
) (types.RollbackLegacyProcessingRunResult, error) {
	runID := strings.TrimSpace(data.RunID)
	if runID == "" || data.ExpectedExecutions <= 0 {
		return types.RollbackLegacyProcessingRunResult{}, errors.New(apiError.InvalidPayload)
	}
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return types.RollbackLegacyProcessingRunResult{}, processingRunError(err)
	}
	defer tx.Rollback()

	var identity struct {
		TenantID         string `db:"tenant_id"`
		StudyInstanceUID string `db:"study_instance_uid"`
	}
	if err = tx.GetContext(ctx, &identity, `
		SELECT tenant_id, study_instance_uid
		FROM ingestion_processing_runs
		WHERE id = $1 AND run_trigger = $2
	`, runID, entity.InferenceIngestionProcessingRunTriggerLegacyImport); err != nil {
		return types.RollbackLegacyProcessingRunResult{}, processingRunError(err)
	}
	lockKey := processingRunStudyLockKey(identity.TenantID, identity.StudyInstanceUID)
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockKey); err != nil {
		return types.RollbackLegacyProcessingRunResult{}, processingRunError(err)
	}

	var lockedRun entity.InferenceIngestionProcessingRun
	if err = tx.GetContext(ctx, &lockedRun, `
		SELECT * FROM ingestion_processing_runs
		WHERE id = $1 AND run_trigger = $2
		FOR UPDATE
	`, runID, entity.InferenceIngestionProcessingRunTriggerLegacyImport); err != nil {
		return types.RollbackLegacyProcessingRunResult{}, processingRunError(err)
	}
	executionIDs := make([]string, 0)
	if err = tx.SelectContext(ctx, &executionIDs, `
		SELECT id FROM ingestion_processing_jobs
		WHERE processing_run_id = $1
		ORDER BY id
		FOR UPDATE
	`, runID); err != nil {
		return types.RollbackLegacyProcessingRunResult{}, processingRunError(err)
	}
	if len(executionIDs) != data.ExpectedExecutions {
		return types.RollbackLegacyProcessingRunResult{}, errors.New(apiError.InvalidPayload)
	}

	result, err := tx.ExecContext(ctx, `
		UPDATE ingestion_processing_jobs
		SET processing_run_id = NULL
		WHERE processing_run_id = $1 AND id = ANY($2)
	`, runID, pq.Array(executionIDs))
	if err != nil {
		return types.RollbackLegacyProcessingRunResult{}, processingRunError(err)
	}
	unlinked, err := result.RowsAffected()
	if err != nil || unlinked != int64(data.ExpectedExecutions) {
		return types.RollbackLegacyProcessingRunResult{}, errors.New(apiError.DatabaseError)
	}
	var remaining int
	if err = tx.GetContext(ctx, &remaining, `
		SELECT COUNT(*) FROM ingestion_processing_jobs WHERE processing_run_id = $1
	`, runID); err != nil {
		return types.RollbackLegacyProcessingRunResult{}, processingRunError(err)
	}
	if remaining != 0 {
		return types.RollbackLegacyProcessingRunResult{}, errors.New(apiError.DatabaseError)
	}
	result, err = tx.ExecContext(ctx, `
		DELETE FROM ingestion_processing_runs
		WHERE id = $1 AND run_trigger = $2
	`, runID, entity.InferenceIngestionProcessingRunTriggerLegacyImport)
	if err != nil {
		return types.RollbackLegacyProcessingRunResult{}, processingRunError(err)
	}
	deleted, err := result.RowsAffected()
	if err != nil || deleted != 1 {
		return types.RollbackLegacyProcessingRunResult{}, errors.New(apiError.DatabaseError)
	}
	if err = tx.Commit(); err != nil {
		return types.RollbackLegacyProcessingRunResult{}, processingRunError(err)
	}
	return types.RollbackLegacyProcessingRunResult{UnlinkedExecutions: int(unlinked)}, nil
}

func validateLegacyProcessingRunExecutions(tenantID string, executions []entity.InferenceIngestionProcessingJob) error {
	models := make(map[string]struct{}, len(executions))
	for _, execution := range executions {
		modelName := strings.ToLower(strings.TrimSpace(execution.ModelName))
		if strings.TrimSpace(execution.ID) == "" || strings.TrimSpace(execution.CandidateID) == "" ||
			strings.TrimSpace(execution.TenantID) != tenantID || modelName == "" {
			return errors.New(apiError.InvalidPayload)
		}
		if _, valid := entity.ParseInferenceIngestionProcessingJobStatus(string(execution.Status)); !valid {
			return errors.New(apiError.InvalidPayload)
		}
		if _, duplicate := models[modelName]; duplicate {
			return errors.New(apiError.InvalidPayload)
		}
		models[modelName] = struct{}{}
	}
	return nil
}

func legacyProcessingRunEvidenceWindow(executions []entity.InferenceIngestionProcessingJob) (time.Time, time.Time) {
	createdAt := executions[0].CreatedAt
	updatedAt := executions[0].UpdatedAt
	for _, execution := range executions[1:] {
		if execution.CreatedAt.Before(createdAt) {
			createdAt = execution.CreatedAt
		}
		if execution.UpdatedAt.After(updatedAt) {
			updatedAt = execution.UpdatedAt
		}
	}
	return createdAt, updatedAt
}

func legacyExecutionsAllCancelled(executions []entity.InferenceIngestionProcessingJob) bool {
	for _, execution := range executions {
		if execution.Status != entity.InferenceIngestionProcessingJobStatusCancelled {
			return false
		}
	}
	return len(executions) > 0
}

// CreateProcessingRunPlan atomically freezes a run and its expected executions.
// An automatic request reuses the active plan. A manual request conflicts until the active run terminates.
func (repository *InferenceProcessingRunRepository) CreateProcessingRunPlan(ctx context.Context, data types.CreateInferenceIngestionProcessingRunPlan) (types.CreateInferenceIngestionProcessingRunPlanResult, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
	}
	defer tx.Rollback()

	lockKey := processingRunStudyLockKey(data.Run.TenantID, data.Run.StudyInstanceUID)
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockKey); err != nil {
		return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
	}

	if data.Run.RunTrigger == entity.InferenceIngestionProcessingRunTriggerViewerRequest || entity.IsPartialExamRunID(data.Run.ID) {
		// Single-model runs (of the viewer, and of a model on an exam that is
		// not complete yet) coexist with study-wide runs but never with
		// another active execution of the same model for the same study.
		if err = ensureNoActiveModelExecution(ctx, tx, data); err != nil {
			return types.CreateInferenceIngestionProcessingRunPlanResult{}, err
		}
		return insertProcessingRunPlan(ctx, tx, data)
	}

	// Automatic plans reuse only an active study-wide run; manual reprocessing
	// conflicts with any active run, including single-model viewer runs.
	activeRunFilter := ""
	if data.Run.RunTrigger == entity.InferenceIngestionProcessingRunTriggerAuto {
		activeRunFilter = viewerRunExclusion
	}
	var activeRun entity.InferenceIngestionProcessingRun
	err = tx.GetContext(ctx, &activeRun, `
		SELECT * FROM ingestion_processing_runs
		WHERE tenant_id = $1 AND study_instance_uid = $2 AND phase <> 'TERMINAL' `+activeRunFilter+`
		ORDER BY run_number DESC LIMIT 1
	`, data.Run.TenantID, data.Run.StudyInstanceUID)
	if err == nil {
		if data.Run.RunTrigger != entity.InferenceIngestionProcessingRunTriggerAuto {
			return types.CreateInferenceIngestionProcessingRunPlanResult{}, errors.New(apiError.DuplicateRecord)
		}

		executions := make([]entity.InferenceIngestionProcessingJob, 0)
		if err = tx.SelectContext(ctx, &executions, `
			SELECT * FROM ingestion_processing_jobs
			WHERE processing_run_id = $1
			ORDER BY created_at ASC, id ASC
		`, activeRun.ID); err != nil {
			return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
		}

		if err = tx.Commit(); err != nil {
			return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
		}
		return types.CreateInferenceIngestionProcessingRunPlanResult{
			Run: activeRun, Executions: executions, Created: false,
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
	}

	if data.FirstRunOnly {
		var hadRun bool
		if err = tx.GetContext(ctx, &hadRun, `
			SELECT EXISTS (SELECT 1 FROM ingestion_processing_runs
			WHERE tenant_id = $1 AND study_instance_uid = $2 `+viewerRunExclusion+`)
		`, data.Run.TenantID, data.Run.StudyInstanceUID); err != nil {
			return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
		}
		if hadRun {
			return types.CreateInferenceIngestionProcessingRunPlanResult{}, errors.New(apiError.DuplicateRecord)
		}
	}

	return insertProcessingRunPlan(ctx, tx, data)
}

// DispatchClaimLifetime is how long a claim that was never finished keeps
// its execution: longer than a dispatch takes, retries and the waking of a
// model included. After it another path may take the execution over (the
// process that claimed it stopped).
const DispatchClaimLifetime = 10 * time.Minute

var dispatchClaimLifetimeSeconds = int(DispatchClaimLifetime / time.Second)

// dispatchClaimRetentionDays is how long a claim is kept: well past the
// time an automatic run may stay open.
const dispatchClaimRetentionDays = 60

// ClaimExecutionForDispatch: see the interface. The claim is one statement:
// the row is inserted, or an expired one is taken over, or nothing changes
// and the execution is someone else's.
func (repository *InferenceProcessingRunRepository) ClaimExecutionForDispatch(ctx context.Context, data types.ClaimExecutionForDispatch) error {
	if strings.TrimSpace(data.Token) == "" {
		return errors.New(apiError.InvalidPayload)
	}
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return processingRunError(err)
	}
	defer tx.Rollback()

	lockKey := processingRunStudyLockKey(data.TenantID, data.StudyInstanceUID)
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockKey); err != nil {
		return processingRunError(err)
	}
	var active int
	if err = tx.GetContext(ctx, &active, `
		SELECT COUNT(*) FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		JOIN ingestion_processing_jobs own
		  ON own.processing_run_id = $4 AND own.candidate_id = $5 AND own.model_name = $3 AND own.tenant_id = $1
		WHERE runs.tenant_id = $1
		  AND jobs.tenant_id = $1
		  AND runs.study_instance_uid = $2
		  AND runs.phase <> 'TERMINAL'
		  AND CAST(runs.run_trigger AS text) = 'VIEWER_REQUEST'
		  AND jobs.model_name = $3
		  AND jobs.status IN ('pending', 'queued', 'running')
		  AND jobs.procedure_phase = own.procedure_phase
	`, data.TenantID, data.StudyInstanceUID, data.ModelName, data.ProcessingRunID, data.CandidateID); err != nil {
		return processingRunError(err)
	}
	if active > 0 {
		return errors.New(apiError.RunAlreadyActive)
	}
	// Claims of runs that ended long ago hold nothing: removed here, a few at
	// a time, so the table stays as small as the work under way.
	if _, err = tx.ExecContext(ctx, `
		DELETE FROM ingestion_dispatch_claims
		WHERE (processing_run_id, candidate_id, model_name) IN (
			SELECT processing_run_id, candidate_id, model_name FROM ingestion_dispatch_claims
			WHERE claimed_at < CURRENT_TIMESTAMP - make_interval(days => $1)
			LIMIT 200
			FOR UPDATE SKIP LOCKED)
	`, dispatchClaimRetentionDays); err != nil {
		return processingRunError(err)
	}
	// A claim that was completed (the execution was sent) is never taken
	// over, however old: only one nobody finished, after its lifetime. Both
	// times are the database's: no clock of a process is compared with it.
	// Taken over, the claim carries the new token: its first holder can no
	// longer end it.
	claimed, err := tx.ExecContext(ctx, `
		INSERT INTO ingestion_dispatch_claims (
			tenant_id, study_instance_uid, processing_run_id, candidate_id, model_name, claimed_at, claim_token
		) VALUES ($1, $2, $3, $4, $5, CURRENT_TIMESTAMP, $7)
		ON CONFLICT (processing_run_id, candidate_id, model_name) DO UPDATE
		SET claimed_at = CURRENT_TIMESTAMP, claim_token = EXCLUDED.claim_token
		WHERE ingestion_dispatch_claims.dispatched_at IS NULL
		  AND ingestion_dispatch_claims.claimed_at < CURRENT_TIMESTAMP - make_interval(secs => $6)
	`, data.TenantID, data.StudyInstanceUID, data.ProcessingRunID, data.CandidateID, data.ModelName, dispatchClaimLifetimeSeconds, data.Token)
	if err != nil {
		return processingRunError(err)
	}
	if rows, rowsErr := claimed.RowsAffected(); rowsErr != nil {
		return processingRunError(rowsErr)
	} else if rows == 0 {
		// Claimed already. Sent, it is never sent again; not sent yet,
		// another path is sending it (or stopped: the claim then expires).
		var sent bool
		if err = tx.GetContext(ctx, &sent, `
			SELECT dispatched_at IS NOT NULL FROM ingestion_dispatch_claims
			WHERE processing_run_id = $1 AND candidate_id = $2 AND model_name = $3
		`, data.ProcessingRunID, data.CandidateID, data.ModelName); err != nil {
			return processingRunError(err)
		}
		if sent {
			return errors.New(apiError.DuplicateRecord)
		}
		return errors.New(apiError.DispatchUnderWay)
	}
	if err = tx.Commit(); err != nil {
		return processingRunError(err)
	}
	return nil
}

// FinishExecutionDispatch: see the interface.
func (repository *InferenceProcessingRunRepository) FinishExecutionDispatch(ctx context.Context, data types.ClaimExecutionForDispatch, sent bool) error {
	// Only the claim that holds the caller's token: one that was taken
	// over after its lifetime is its new holder's.
	statement := `DELETE FROM ingestion_dispatch_claims
		WHERE processing_run_id = $1 AND candidate_id = $2 AND model_name = $3 AND tenant_id = $4 AND dispatched_at IS NULL
		  AND claim_token = $5`
	if sent {
		statement = `UPDATE ingestion_dispatch_claims SET dispatched_at = CURRENT_TIMESTAMP
		WHERE processing_run_id = $1 AND candidate_id = $2 AND model_name = $3 AND tenant_id = $4 AND dispatched_at IS NULL
		  AND claim_token = $5`
	}
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return processingRunError(err)
	}
	defer tx.Rollback()
	ended, err := tx.ExecContext(ctx, statement, data.ProcessingRunID, data.CandidateID, data.ModelName, data.TenantID, data.Token)
	if err != nil {
		return processingRunError(err)
	}
	if err = tx.Commit(); err != nil {
		return processingRunError(err)
	}
	if rows, rowsErr := ended.RowsAffected(); rowsErr == nil && rows == 0 {
		return errors.New(apiError.MissingRecord)
	}
	return nil
}

// ViewerRunActiveForModel: see the interface.
func (repository *InferenceProcessingRunRepository) ViewerRunActiveForModel(ctx context.Context, tenantID, studyInstanceUID, modelName string) (bool, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return false, processingRunError(err)
	}
	defer tx.Rollback()
	var active int
	if err = tx.GetContext(ctx, &active, `
		SELECT COUNT(*) FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE runs.tenant_id = $1
		  AND jobs.tenant_id = $1
		  AND runs.study_instance_uid = $2
		  AND runs.phase <> 'TERMINAL'
		  AND CAST(runs.run_trigger AS text) = 'VIEWER_REQUEST'
		  AND jobs.model_name = $3
		  AND jobs.status IN ('pending', 'queued', 'running')
		  AND jobs.procedure_phase = 'diagnostic'
	`, tenantID, studyInstanceUID, modelName); err != nil {
		return false, processingRunError(err)
	}
	return active > 0, nil
}

// diagnosticRunsOnly leaves out the run of another procedure phase than the
// diagnostic one (a viewer run with a declared phase, one execution): the
// history of an exam lists the runs whose result stands as a model's result.
// Such a run is read by its ID, where its phase is named.
const diagnosticRunsOnly = `AND NOT EXISTS (
			SELECT 1 FROM ingestion_processing_jobs phase_jobs
			WHERE phase_jobs.processing_run_id = ingestion_processing_runs.id
			  AND phase_jobs.procedure_phase <> 'diagnostic')`

// viewerRunExclusion keeps study-wide run lookups independent of single-model
// runs: those of the viewer, the retries of skipped studies and the runs of
// a model on an exam that is not complete yet (no run has such an id while
// those are off). The text cast avoids depending on the enum value at parse
// time.
// CAST, not "::": selectStudyRun is a named query, where sqlx turns "::" into ":".
const viewerRunExclusion = "AND CAST(run_trigger AS text) <> 'VIEWER_REQUEST' AND id NOT LIKE 'skip-retry-%' AND id NOT LIKE 'partial-exam-%'"

// staleUndispatchedExecution matches a pending execution that was never sent to
// study-service and that the processing reconciler has already reported as
// EXPECTED_JOB_MISSING. Such executions will never run (the reconciler leaves
// them for operator attention), so they must not block a viewer run.
const staleUndispatchedExecution = `jobs.status = 'pending' AND jobs.study_service_job_id IS NULL AND COALESCE(runs.attention_reasons, '[]'::jsonb) @> '[{"code": "EXPECTED_JOB_MISSING"}]'::jsonb`

// unclaimedExecution keeps an execution that a path is sending (a claim
// younger than DispatchClaimLifetime) from counting as never sent: the flag
// above is the run's, raised for any of its executions.
var unclaimedExecution = fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM ingestion_dispatch_claims claims
			WHERE claims.processing_run_id = jobs.processing_run_id
			  AND claims.candidate_id = jobs.candidate_id
			  AND claims.model_name = jobs.model_name
			  AND claims.claimed_at >= CURRENT_TIMESTAMP - make_interval(secs => %d))`, dispatchClaimLifetimeSeconds)

// staleUndispatchedExecutionRule is staleUndispatchedExecution, and with the
// exam completeness gate on (the only writer of claims) unclaimedExecution.
func staleUndispatchedExecutionRule() string {
	if !orthancProvider.ExamCompleteGateEnabled() {
		return staleUndispatchedExecution
	}
	return staleUndispatchedExecution + " AND " + unclaimedExecution
}

func ensureNoActiveModelExecution(ctx context.Context, tx *sqlx.Tx, data types.CreateInferenceIngestionProcessingRunPlan) error {
	// A model runs once at a time per procedure phase, as in study-service: a
	// post-PCI run declared by the user does not wait for a diagnostic one.
	for _, execution := range data.Executions {
		if err := ensureNoActiveExecutionOfPhase(ctx, tx, data, execution); err != nil {
			return err
		}
	}
	if len(data.Executions) == 0 {
		return errors.New(apiError.InvalidPayload)
	}
	return nil
}

func ensureNoActiveExecutionOfPhase(
	ctx context.Context, tx *sqlx.Tx,
	data types.CreateInferenceIngestionProcessingRunPlan,
	execution types.CreateInferenceIngestionProcessingExecution,
) error {
	modelNames := []string{execution.ModelName}
	var active int
	if err := tx.GetContext(ctx, &active, `
		SELECT COUNT(*) FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE runs.tenant_id = $1
		  AND jobs.tenant_id = $1
		  AND runs.study_instance_uid = $2
		  AND runs.phase <> 'TERMINAL'
		  AND jobs.model_name = ANY($3)
		  AND jobs.status IN ('pending', 'queued', 'running')
		  AND jobs.procedure_phase = $4
		  AND NOT (`+staleUndispatchedExecutionRule()+`)
	`, data.Run.TenantID, data.Run.StudyInstanceUID, pq.Array(modelNames),
		types.ExecutionProcedurePhase(execution.ProcedurePhase)); err != nil {
		return processingRunError(err)
	}
	if active > 0 {
		return errors.New(apiError.DuplicateRecord)
	}
	return nil
}

func insertProcessingRunPlan(ctx context.Context, tx *sqlx.Tx, data types.CreateInferenceIngestionProcessingRunPlan) (types.CreateInferenceIngestionProcessingRunPlanResult, error) {
	var err error
	var runNumber int
	if err = tx.GetContext(ctx, &runNumber, `
		SELECT COALESCE(MAX(run_number), 0) + 1
		FROM ingestion_processing_runs
		WHERE tenant_id = $1 AND study_instance_uid = $2
	`, data.Run.TenantID, data.Run.StudyInstanceUID); err != nil {
		return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
	}

	var run entity.InferenceIngestionProcessingRun
	if err = tx.GetContext(ctx, &run, `
		INSERT INTO ingestion_processing_runs (
			id, tenant_id, study_instance_uid, run_number, run_trigger, phase, requested_by_user_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING *
	`, data.Run.ID, data.Run.TenantID, data.Run.StudyInstanceUID, runNumber, data.Run.RunTrigger, data.Run.Phase, data.Run.RequestedByUserID); err != nil {
		return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
	}
	// Before the executions: the AI usage log trigger reads the origin when
	// each execution is inserted.
	if origin := strings.TrimSpace(data.Run.RunOrigin); origin != "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO ingestion_processing_run_origins (run_id, origin) VALUES ($1, $2)`, run.ID, origin); err != nil {
			return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
		}
	}

	executions := make([]entity.InferenceIngestionProcessingJob, 0, len(data.Executions))
	for _, expected := range data.Executions {
		var execution entity.InferenceIngestionProcessingJob
		arguments := []interface{}{expected.ID, run.ID, expected.CandidateID, run.TenantID, expected.ModelName,
			expected.ModelVersion, expected.Modality, entity.InferenceIngestionProcessingJobStatusPending,
			types.ExecutionProcedurePhase(expected.ProcedurePhase)}
		statement := `
			INSERT INTO ingestion_processing_jobs (
				id, processing_run_id, candidate_id, tenant_id, model_name,
				model_version, modality, status, procedure_phase
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING *
		`
		if expected.ExamCoverage != nil {
			// Only with runs on a partial exam enabled: the execution is
			// born with what it was sent, or with the unknown coverage.
			statement = `
			INSERT INTO ingestion_processing_jobs (
				id, processing_run_id, candidate_id, tenant_id, model_name,
				model_version, modality, status, procedure_phase, exam_coverage
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, CAST($10 AS jsonb))
			RETURNING *
		`
			arguments = append(arguments, *expected.ExamCoverage)
		}
		if err = tx.GetContext(ctx, &execution, statement, arguments...); err != nil {
			return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
		}
		executions = append(executions, execution)
	}

	if err = tx.Commit(); err != nil {
		return types.CreateInferenceIngestionProcessingRunPlanResult{}, processingRunError(err)
	}
	return types.CreateInferenceIngestionProcessingRunPlanResult{
		Run: run, Executions: executions, Created: true,
	}, nil
}

func (repository *InferenceProcessingRunRepository) selectStudyRun(ctx context.Context, tenantID, studyInstanceUID, suffix string) (entity.InferenceIngestionProcessingRun, error) {
	var run entity.InferenceIngestionProcessingRun
	query := `SELECT * FROM ingestion_processing_runs
		WHERE tenant_id = :tenant_id AND study_instance_uid = :study_instance_uid ` + suffix
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(query, map[string]interface{}{
		"tenant_id": tenantID, "study_instance_uid": studyInstanceUID,
	}, &run)
	return run, processingRunError(err)
}

// SelectActiveProcessingRun returns the tenant-scoped non-terminal run for a study.
func (repository *InferenceProcessingRunRepository) SelectActiveProcessingRun(ctx context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error) {
	return repository.selectStudyRun(ctx, tenantID, studyInstanceUID, "AND phase <> 'TERMINAL' "+viewerRunExclusion+" ORDER BY run_number DESC LIMIT 1")
}

// SelectProcessingRun returns one tenant-scoped processing run by ID.
func (repository *InferenceProcessingRunRepository) SelectProcessingRun(ctx context.Context, tenantID, processingRunID string) (entity.InferenceIngestionProcessingRun, error) {
	var run entity.InferenceIngestionProcessingRun
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(`
		SELECT * FROM ingestion_processing_runs
		WHERE tenant_id = :tenant_id AND id = :processing_run_id
	`, map[string]interface{}{
		"tenant_id": tenantID, "processing_run_id": processingRunID,
	}, &run)
	return run, processingRunError(err)
}

// SelectLatestStudyWideProcessingRun returns the newest tenant-scoped run for
// a study that is not a single-model viewer run.
func (repository *InferenceProcessingRunRepository) SelectLatestStudyWideProcessingRun(ctx context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error) {
	return repository.selectStudyRun(ctx, tenantID, studyInstanceUID, viewerRunExclusion+" ORDER BY run_number DESC LIMIT 1")
}

// SelectLatestProcessingRun returns the newest tenant-scoped run for a study.
func (repository *InferenceProcessingRunRepository) SelectLatestProcessingRun(ctx context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error) {
	return repository.selectStudyRun(ctx, tenantID, studyInstanceUID, "ORDER BY run_number DESC LIMIT 1")
}

// ListProcessingRunHistory returns tenant-scoped runs ordered newest first.
func (repository *InferenceProcessingRunRepository) ListProcessingRunHistory(ctx context.Context, data types.ListInferenceIngestionProcessingRuns) ([]entity.InferenceIngestionProcessingRun, error) {
	runs := make([]entity.InferenceIngestionProcessingRun, 0)
	var arguments interface{} = data
	args := map[string]interface{}{
		"tenant_id": data.TenantID, "study_instance_uid": data.StudyInstanceUID, "limit": data.Limit, "offset": data.Offset,
	}
	hiddenRuns := hiddenRunsFilter("ingestion_processing_runs", args)
	if hiddenRuns != "" {
		arguments = args
	}
	err := repository.PostgresSQLDBHandlerInterface.Query(`
		SELECT * FROM ingestion_processing_runs
		WHERE tenant_id = :tenant_id AND study_instance_uid = :study_instance_uid
		`+diagnosticRunsOnly+hiddenRuns+`
		ORDER BY run_number DESC LIMIT :limit OFFSET :offset
	`, arguments, &runs)
	return runs, processingRunError(err)
}

// ListProcessingRunHistoryPage returns bounded tenant-scoped runs newest first.
// One extra row is requested to derive HasMore without a count query.
func (repository *InferenceProcessingRunRepository) ListProcessingRunHistoryPage(ctx context.Context, data types.ListInferenceIngestionProcessingRuns) (types.InferenceIngestionProcessingRunHistoryPage, error) {
	query := data
	query.Limit++

	runs, err := repository.ListProcessingRunHistory(ctx, query)
	if err != nil {
		return types.InferenceIngestionProcessingRunHistoryPage{}, err
	}

	hasMore := len(runs) > data.Limit
	if hasMore {
		runs = runs[:data.Limit]
	}

	return types.InferenceIngestionProcessingRunHistoryPage{Runs: runs, HasMore: hasMore}, nil
}

// ListProcessingRunsForReconciliation returns a bounded active worker batch.
// Terminal runs remain queryable by the worklist APIs but are never selected
// for continuous reconciliation. The repository performs a coarse
// earliest-threshold filter; the service applies the exact pending, queued,
// running, and model-specific thresholds.
func (repository *InferenceProcessingRunRepository) ListProcessingRunsForReconciliation(
	ctx context.Context,
	data types.ListInferenceIngestionProcessingRunsForReconciliation,
) ([]entity.InferenceIngestionProcessingRun, error) {
	runs := make([]entity.InferenceIngestionProcessingRun, 0)
	err := repository.PostgresSQLDBHandlerInterface.Query(`
		SELECT runs.* FROM ingestion_processing_runs runs
		WHERE runs.phase <> 'TERMINAL'
		  AND (
			runs.attention_required = TRUE
			OR (
				runs.updated_at <= :active_stale_before
				OR EXISTS (
					SELECT 1 FROM ingestion_processing_jobs jobs
					WHERE jobs.processing_run_id = runs.id
					  AND jobs.status IN ('pending', 'queued', 'running')
					  AND jobs.updated_at <= :active_stale_before
				)
			  )
		   )
		ORDER BY runs.attention_required DESC, runs.updated_at ASC, runs.id ASC
		LIMIT :limit
	`, data, &runs)
	return runs, processingRunError(err)
}

// RecordProcessingRunReconciliationAttempt keeps failure tracking durable
// across worker and service restarts. The increment/reset is one atomic update.
func (repository *InferenceProcessingRunRepository) RecordProcessingRunReconciliationAttempt(
	ctx context.Context,
	data types.RecordInferenceIngestionProcessingRunReconciliationAttempt,
) (entity.InferenceIngestionProcessingRun, error) {
	var run entity.InferenceIngestionProcessingRun
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(`
		UPDATE ingestion_processing_runs SET
			reconciliation_failure_count = CASE
				WHEN :succeeded THEN 0
				ELSE reconciliation_failure_count + 1
			END,
			last_reconciliation_at = :attempted_at
		WHERE id = :id AND tenant_id = :tenant_id
		RETURNING *
	`, data, &run)
	return run, processingRunError(err)
}

// ListProcessingRunExecutions returns the expected model executions for a tenant-scoped run.
func (repository *InferenceProcessingRunRepository) ListProcessingRunExecutions(ctx context.Context, tenantID, processingRunID string) ([]entity.InferenceIngestionProcessingJob, error) {
	executions := make([]entity.InferenceIngestionProcessingJob, 0)
	err := repository.PostgresSQLDBHandlerInterface.Query(`
		SELECT jobs.* FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE runs.tenant_id = :tenant_id AND runs.id = :processing_run_id
		ORDER BY jobs.created_at ASC, jobs.id ASC
	`, map[string]interface{}{"tenant_id": tenantID, "processing_run_id": processingRunID}, &executions)
	return executions, processingRunError(err)
}

// ListProcessingRunExecutionsByRunIDs loads all model executions for a bounded
// tenant-scoped history page in one query. Results are grouped by newest run and
// retain the frozen model-plan order within each run.
func (repository *InferenceProcessingRunRepository) ListProcessingRunExecutionsByRunIDs(ctx context.Context, data types.ListInferenceIngestionProcessingRunExecutions) ([]entity.InferenceIngestionProcessingJob, error) {
	executions := make([]entity.InferenceIngestionProcessingJob, 0)
	if len(data.ProcessingRunIDs) == 0 {
		return executions, nil
	}

	err := repository.PostgresSQLDBHandlerInterface.Query(`
		SELECT jobs.* FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE runs.tenant_id = :tenant_id
		  AND runs.id = ANY(:processing_run_ids)
		ORDER BY runs.run_number DESC, jobs.created_at ASC, jobs.id ASC
	`, map[string]interface{}{
		"tenant_id": data.TenantID, "processing_run_ids": pq.Array(data.ProcessingRunIDs),
	}, &executions)
	return executions, processingRunError(err)
}

// SelectProcessingRunExecution returns one exact tenant/run/candidate/model execution.
func (repository *InferenceProcessingRunRepository) SelectProcessingRunExecution(ctx context.Context, tenantID, processingRunID, candidateID, modelName string) (entity.InferenceIngestionProcessingJob, error) {
	var execution entity.InferenceIngestionProcessingJob
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(`
		SELECT jobs.* FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE runs.tenant_id = :tenant_id
		  AND runs.id = :processing_run_id
		  AND jobs.candidate_id = :candidate_id
		  AND jobs.model_name = :model_name
	`, map[string]interface{}{
		"tenant_id": tenantID, "processing_run_id": processingRunID,
		"candidate_id": candidateID, "model_name": modelName,
	}, &execution)
	return execution, processingRunError(err)
}

// SelectProcessingRunExecutionByStudyServiceJob finds a run's execution by the
// study-service job that ran it: the callback of a model renamed in
// study-service (EchoAlign) no longer carries the name the execution was
// created with.
func (repository *InferenceProcessingRunRepository) SelectProcessingRunExecutionByStudyServiceJob(ctx context.Context, tenantID, processingRunID, candidateID, studyServiceJobID string) (entity.InferenceIngestionProcessingJob, error) {
	var execution entity.InferenceIngestionProcessingJob
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(`
		SELECT jobs.* FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE runs.tenant_id = :tenant_id
		  AND jobs.tenant_id = :tenant_id
		  AND runs.id = :processing_run_id
		  AND jobs.candidate_id = :candidate_id
		  AND jobs.study_service_job_id = :study_service_job_id
	`, map[string]interface{}{
		"tenant_id": tenantID, "processing_run_id": processingRunID,
		"candidate_id": candidateID, "study_service_job_id": studyServiceJobID,
	}, &execution)
	return execution, processingRunError(err)
}

// SelectProcessingRunExecutionByID returns one execution only when its ID and
// parent run both belong to the authenticated tenant.
func (repository *InferenceProcessingRunRepository) SelectProcessingRunExecutionByID(ctx context.Context, tenantID, processingRunID, executionID string) (entity.InferenceIngestionProcessingJob, error) {
	var execution entity.InferenceIngestionProcessingJob
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(`
		SELECT jobs.* FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
		WHERE runs.tenant_id = :tenant_id
		  AND jobs.tenant_id = :tenant_id
		  AND runs.id = :processing_run_id
		  AND jobs.id = :execution_id
	`, map[string]interface{}{
		"tenant_id": tenantID, "processing_run_id": processingRunID, "execution_id": executionID,
	}, &execution)
	return execution, processingRunError(err)
}

// SelectReportStudy returns the study of the stored report that a run, an
// execution and a study-service job name together. The empty ones are left
// out, but a run or an execution is required: the job alone has no index. The
// record is missing unless all of them belong to the same execution.
func (repository *InferenceProcessingRunRepository) SelectReportStudy(_ context.Context, tenantID, processingRunID, executionID, studyServiceJobID string) (string, error) {
	var study string
	var query string
	switch {
	case executionID != "":
		query = `
			SELECT candidates.study_instance_uid FROM ingestion_processing_jobs jobs
			JOIN ingestion_candidates candidates ON candidates.id = jobs.candidate_id
			WHERE jobs.id = :execution_id AND jobs.tenant_id = :tenant_id`
		if processingRunID != "" {
			query += ` AND jobs.processing_run_id = :processing_run_id`
		}
		if studyServiceJobID != "" {
			query += ` AND jobs.study_service_job_id = :study_service_job_id`
		}
	case processingRunID != "" && studyServiceJobID != "":
		query = `
			SELECT candidates.study_instance_uid FROM ingestion_processing_jobs jobs
			JOIN ingestion_candidates candidates ON candidates.id = jobs.candidate_id
			WHERE jobs.processing_run_id = :processing_run_id AND jobs.tenant_id = :tenant_id
			  AND jobs.study_service_job_id = :study_service_job_id
			LIMIT 1`
	case processingRunID != "":
		query = `
			SELECT study_instance_uid FROM ingestion_processing_runs
			WHERE id = :processing_run_id AND tenant_id = :tenant_id`
	default:
		return "", errors.New(apiError.InvalidPayload)
	}
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(query, map[string]interface{}{
		"tenant_id": tenantID, "processing_run_id": processingRunID,
		"execution_id": executionID, "study_service_job_id": studyServiceJobID,
	}, &study)
	return study, processingRunError(err)
}

// SelectExecutionProcedurePhase returns the procedure phase of one
// tenant-scoped execution, and the study-service job that ran it ("" when
// none is recorded).
func (repository *InferenceProcessingRunRepository) SelectExecutionProcedurePhase(_ context.Context, tenantID, executionID string) (string, string, error) {
	var row struct {
		Phase string `db:"procedure_phase"`
		JobID string `db:"study_service_job_id"`
	}
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(`
		SELECT procedure_phase, COALESCE(study_service_job_id, '') AS study_service_job_id
		FROM ingestion_processing_jobs
		WHERE id = :execution_id AND tenant_id = :tenant_id
	`, map[string]interface{}{"tenant_id": tenantID, "execution_id": executionID}, &row)
	return row.Phase, strings.TrimSpace(row.JobID), processingRunError(err)
}

// UpdateProcessingRunAggregate applies an optimistic versioned aggregate update.
func (repository *InferenceProcessingRunRepository) UpdateProcessingRunAggregate(ctx context.Context, data types.UpdateInferenceIngestionProcessingRunAggregate) (entity.InferenceIngestionProcessingRun, error) {
	var run entity.InferenceIngestionProcessingRun
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(`
		UPDATE ingestion_processing_runs SET
			phase = :phase, outcome = :outcome,
			attention_required = :attention_required, attention_reasons = :attention_reasons,
			started_at = :started_at, completed_at = :completed_at, version = version + 1
		WHERE id = :id AND tenant_id = :tenant_id AND version = :expected_version
		RETURNING *
	`, data, &run)
	if !errors.Is(err, sql.ErrNoRows) {
		return run, processingRunError(err)
	}

	var existing entity.InferenceIngestionProcessingRun
	lookupErr := repository.PostgresSQLDBHandlerInterface.QueryRow(
		"SELECT * FROM ingestion_processing_runs WHERE id = :id AND tenant_id = :tenant_id",
		map[string]interface{}{"id": data.ID, "tenant_id": data.TenantID}, &existing,
	)
	if lookupErr == nil {
		return entity.InferenceIngestionProcessingRun{}, errors.New(apiError.DuplicateRecord)
	}
	return entity.InferenceIngestionProcessingRun{}, processingRunError(lookupErr)
}

// SelectProcessingRunNotificationJobs returns the distinct ingestion jobs
// behind a run (run -> executions -> candidates -> jobs) with the fields the
// notification audience needs. One automatic run can span several jobs.
func (repository *InferenceProcessingRunRepository) SelectProcessingRunNotificationJobs(ctx context.Context, tenantID, processingRunID string) ([]types.ProcessingRunNotificationJob, error) {
	jobs := make([]types.ProcessingRunNotificationJob, 0)
	err := repository.PostgresSQLDBHandlerInterface.Query(`
		SELECT DISTINCT ingestion_jobs.id AS ingestion_job_id,
			ingestion_jobs.created_by_user_id,
			ingestion_jobs.notifications_enabled
		FROM ingestion_processing_jobs executions
		JOIN ingestion_processing_runs runs ON runs.id = executions.processing_run_id
		JOIN ingestion_candidates candidates ON candidates.id = executions.candidate_id
		JOIN ingestion_jobs ON ingestion_jobs.id = candidates.ingestion_job_id
		WHERE runs.tenant_id = :tenant_id AND runs.id = :processing_run_id
		ORDER BY ingestion_jobs.id
	`, map[string]interface{}{"tenant_id": tenantID, "processing_run_id": processingRunID}, &jobs)
	return jobs, processingRunError(err)
}
