package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// The runs of a model on an exam that is not wholly stored yet
// (service/partial_exam.go; migration 000035). What such a run was sent is
// kept on its execution (exam_coverage), written before it is sent and
// never changed: nothing here is a record beside the execution.

// TakeExecutionExamCoverage gives an execution that is about to be sent its
// coverage, once: the proposed one replaces the unknown coverage the
// execution was born with (and no coverage at all, when fillEmpty: the
// execution was created before runs on a partial exam were enabled). A
// coverage that was already taken stays, and is the one returned: what a
// run was sent is said once. Nil: the execution has none and none was
// given (created and sent with the feature off); nothing is written then.
func (repository *InferenceProcessingRunRepository) TakeExecutionExamCoverage(
	ctx context.Context, tenantID, processingRunID, candidateID, modelName string, proposed entity.ExamCoverage, fillEmpty bool,
) (*entity.ExamCoverage, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return nil, processingRunError(err)
	}
	defer tx.Rollback()
	var stored struct {
		ExamCoverage *entity.ExamCoverage `db:"exam_coverage"`
	}
	err = tx.GetContext(ctx, &stored, `
		UPDATE ingestion_processing_jobs
		SET exam_coverage = CASE
			WHEN exam_coverage->>'reason' = 'unknown' OR (exam_coverage IS NULL AND $6)
			THEN CAST($5 AS jsonb) ELSE exam_coverage END
		WHERE tenant_id = $1 AND processing_run_id = $2 AND candidate_id = $3 AND model_name = $4
		  AND (exam_coverage IS NOT NULL OR $6)
		RETURNING exam_coverage
	`, tenantID, processingRunID, candidateID, modelName, proposed, fillEmpty)
	if errors.Is(err, sql.ErrNoRows) && !fillEmpty {
		return nil, nil // no coverage is stored, and none is given
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New(apiError.MissingRecord)
	}
	if err != nil {
		return nil, processingRunError(err)
	}
	if err = tx.Commit(); err != nil {
		return nil, processingRunError(err)
	}
	return stored.ExamCoverage, nil
}

// ListPartialExamExecutions returns the executions of a candidate's model
// in runs on a partial exam, oldest first: what was tried on the exam before
// it was complete, and what became of each try.
func (repository *InferenceProcessingRunRepository) ListPartialExamExecutions(ctx context.Context, tenantID, candidateID, modelName string) ([]types.PartialExamExecution, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return nil, processingRunError(err)
	}
	defer tx.Rollback()
	executions := []types.PartialExamExecution{}
	err = tx.SelectContext(ctx, &executions, `
		SELECT jobs.id AS execution_id, jobs.processing_run_id, jobs.exam_coverage,
		       CAST(jobs.status AS text) AS status,
		       COALESCE(jobs.skip_reason_code, '') AS skip_reason_code,
		       (jobs.study_service_job_id IS NOT NULL) AS sent
		FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id AND runs.tenant_id = jobs.tenant_id
		WHERE jobs.tenant_id = $1 AND jobs.candidate_id = $2 AND jobs.model_name = $3
		  AND runs.id LIKE 'partial-exam-%'
		ORDER BY runs.run_number, jobs.created_at, jobs.id
	`, tenantID, candidateID, modelName)
	return executions, processingRunError(err)
}

// WholeExamExecutionExists reports whether the model has, on the exam, an
// execution that is not one on a part of it and is waiting, running or
// completed (one that waits has not taken its coverage yet): a run on a
// part of the exam then adds nothing.
func (repository *InferenceProcessingRunRepository) WholeExamExecutionExists(ctx context.Context, tenantID, studyInstanceUID, modelName string) (bool, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return false, processingRunError(err)
	}
	defer tx.Rollback()
	var found int
	err = tx.GetContext(ctx, &found, `
		SELECT COUNT(*) FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id AND runs.tenant_id = jobs.tenant_id
		WHERE jobs.tenant_id = $1 AND runs.study_instance_uid = $2 AND jobs.model_name = $3
		  AND jobs.procedure_phase = 'diagnostic'
		  AND runs.id NOT LIKE 'partial-exam-%'
		  AND (jobs.exam_coverage IS NULL OR jobs.exam_coverage->>'kind' = 'whole'
		       OR (jobs.exam_coverage->>'reason' = 'unknown' AND CAST(jobs.status AS text) <> 'completed'))
		  AND CAST(jobs.status AS text) IN ('pending', 'queued', 'running', 'completed')
	`, tenantID, studyInstanceUID, modelName)
	return found > 0, processingRunError(err)
}

// PartialExamJobIDs returns the study-service jobs of the model's runs on a
// part of the exam: the run on the whole exam is never one of them.
func (repository *InferenceProcessingRunRepository) PartialExamJobIDs(ctx context.Context, tenantID, studyInstanceUID, modelName string) ([]string, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return nil, processingRunError(err)
	}
	defer tx.Rollback()
	jobIDs := []string{}
	err = tx.SelectContext(ctx, &jobIDs, `
		SELECT jobs.study_service_job_id FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id AND runs.tenant_id = jobs.tenant_id
		WHERE jobs.tenant_id = $1 AND runs.study_instance_uid = $2 AND jobs.model_name = $3
		  AND jobs.study_service_job_id IS NOT NULL
		  AND jobs.exam_coverage IS NOT NULL AND jobs.exam_coverage->>'kind' IS DISTINCT FROM 'whole'
	`, tenantID, studyInstanceUID, modelName)
	return jobIDs, processingRunError(err)
}

// ListStudyExamCoverage returns what the executions of an exam were sent of
// it, for those that say so or are of a run on a part of the exam: the
// record a result's finality is decided from, by the study-service job or
// the execution a reader names. An execution of the post-PCI phase is
// returned too, with or without a coverage. Empty: no execution of the exam
// says anything, and its results are final as they always were.
func (repository *InferenceProcessingRunRepository) ListStudyExamCoverage(ctx context.Context, tenantID, studyInstanceUID string) ([]types.ExecutionExamCoverage, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return nil, processingRunError(err)
	}
	defer tx.Rollback()
	rows := []types.ExecutionExamCoverage{}
	err = tx.SelectContext(ctx, &rows, `
		SELECT jobs.id AS execution_id, jobs.processing_run_id,
		       COALESCE(jobs.study_service_job_id, '') AS study_service_job_id, jobs.exam_coverage,
		       jobs.procedure_phase
		FROM ingestion_processing_jobs jobs
		JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id AND runs.tenant_id = jobs.tenant_id
		WHERE jobs.tenant_id = $1 AND runs.study_instance_uid = $2
		  AND (jobs.exam_coverage IS NOT NULL OR runs.id LIKE 'partial-exam-%' OR jobs.procedure_phase = 'post_pci')
	`, tenantID, studyInstanceUID)
	return rows, processingRunError(err)
}

// PartialRunStanding says what the other runs of an exam are, for a run on
// a part of it (the rule of ListWorklistStudyStatuses, for the live event):
// whole, one of them is not on a part of the exam, and is the one the work
// list shows; partialResult, one of them is on a part of the exam and gave
// a result.
func (repository *InferenceProcessingRunRepository) PartialRunStanding(ctx context.Context, tenantID, studyInstanceUID, processingRunID string) (whole, partialResult bool, err error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return false, false, processingRunError(err)
	}
	defer tx.Rollback()
	var standing struct {
		Whole         bool `db:"whole"`
		PartialResult bool `db:"partial_result"`
	}
	err = tx.GetContext(ctx, &standing, `
		SELECT COALESCE(BOOL_OR(NOT others.on_a_part), FALSE) AS whole,
		       COALESCE(BOOL_OR(others.on_a_part AND others.gave_result), FALSE) AS partial_result
		FROM (
			SELECT EXISTS (
					SELECT 1 FROM ingestion_processing_jobs part
					WHERE part.processing_run_id = selected_run.id AND part.tenant_id = selected_run.tenant_id
					  AND `+provisionalExecutionSQL("selected_run", "part")+`) AS on_a_part,
			       EXISTS (
					SELECT 1 FROM ingestion_processing_jobs gave
					WHERE gave.processing_run_id = selected_run.id AND gave.tenant_id = selected_run.tenant_id
					  AND gave.status = 'completed') AS gave_result
			FROM ingestion_processing_runs selected_run
			WHERE selected_run.tenant_id = $1 AND selected_run.study_instance_uid = $2 AND selected_run.id <> $3
			  AND NOT EXISTS (
				SELECT 1 FROM ingestion_processing_jobs phase_jobs
				WHERE phase_jobs.processing_run_id = selected_run.id
				  AND phase_jobs.procedure_phase <> 'diagnostic')
		) others
	`, tenantID, studyInstanceUID, processingRunID)
	return standing.Whole, standing.PartialResult, processingRunError(err)
}

// partialExamProgressRetentionDays is how long the clock of a candidate is
// kept after it last moved: well past the time a retrieval may stay open.
const partialExamProgressRetentionDays = 60

// NotePartialExamProgress records how many series of a candidate's exam are
// wholly stored and returns for how long that number has not changed, on
// the database's clock.
func (repository *InferenceProcessingRunRepository) NotePartialExamProgress(ctx context.Context, tenantID, candidateID, modelName string, completeSeries int) (time.Duration, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return 0, processingRunError(err)
	}
	defer tx.Rollback()
	var unchangedSeconds float64
	if err = tx.GetContext(ctx, &unchangedSeconds, `
		INSERT INTO ingestion_partial_exam_progress AS progress (tenant_id, candidate_id, model_name, complete_series)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (candidate_id, model_name) DO UPDATE
		SET complete_series = EXCLUDED.complete_series,
		    changed_at = CASE WHEN progress.complete_series = EXCLUDED.complete_series
		                      THEN progress.changed_at ELSE CURRENT_TIMESTAMP END
		RETURNING EXTRACT(EPOCH FROM (CURRENT_TIMESTAMP - changed_at))
	`, tenantID, candidateID, modelName, completeSeries); err != nil {
		return 0, processingRunError(err)
	}
	// The clock of a candidate that was closed long ago is of no use:
	// removed here by age (indexed), a few at a time, as the dispatch
	// claims are.
	if _, err = tx.ExecContext(ctx, `
		DELETE FROM ingestion_partial_exam_progress
		WHERE (candidate_id, model_name) IN (
			SELECT candidate_id, model_name FROM ingestion_partial_exam_progress
			WHERE changed_at < CURRENT_TIMESTAMP - make_interval(days => $1)
			LIMIT 200
			FOR UPDATE SKIP LOCKED)
	`, partialExamProgressRetentionDays); err != nil {
		return 0, processingRunError(err)
	}
	if err = tx.Commit(); err != nil {
		return 0, processingRunError(err)
	}
	return time.Duration(unchangedSeconds * float64(time.Second)), nil
}

// SavePartialExamRule keeps the partial_exam block of a model's facts, as
// read from its container: the rule is then known while the container
// sleeps, and after a restart of api-pacs. One row per container.
func (repository *InferenceProcessingRunRepository) SavePartialExamRule(ctx context.Context, containerID, modelVersion string, block []byte) error {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return processingRunError(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO ingestion_partial_exam_rules (container_id, model_version, rule, read_at)
		VALUES ($1, $2, CAST($3 AS jsonb), CURRENT_TIMESTAMP)
		ON CONFLICT (container_id) DO UPDATE
		SET model_version = EXCLUDED.model_version, rule = EXCLUDED.rule, read_at = CURRENT_TIMESTAMP
	`, containerID, modelVersion, string(block)); err != nil {
		return processingRunError(err)
	}
	return processingRunError(tx.Commit())
}

// LoadPartialExamRule returns the block kept of a container and the model
// version it was read from; found is false when none was kept.
func (repository *InferenceProcessingRunRepository) LoadPartialExamRule(ctx context.Context, containerID string) (modelVersion string, block []byte, found bool, err error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return "", nil, false, processingRunError(err)
	}
	defer tx.Rollback()
	var kept struct {
		ModelVersion string `db:"model_version"`
		Rule         string `db:"rule"`
	}
	err = tx.GetContext(ctx, &kept, `
		SELECT model_version, CAST(rule AS text) AS rule FROM ingestion_partial_exam_rules WHERE container_id = $1
	`, containerID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, processingRunError(err)
	}
	return kept.ModelVersion, []byte(kept.Rule), true, nil
}
