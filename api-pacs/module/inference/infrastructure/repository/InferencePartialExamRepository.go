package repository

import (
	"context"
	"time"

	"github.com/lib/pq"

	"api-pacs/module/inference/infrastructure/repository/types"
)

// The runs of a model on an exam that is not wholly stored yet
// (service/partial_exam.go; migration 000035). These tables are read and
// written only with the partial-exam switch on.

// RecordPartialExamRun stores, or replaces, the record of a run that is
// about to be sent on a partial exam.
func (repository *InferenceProcessingRunRepository) RecordPartialExamRun(ctx context.Context, run types.PartialExamRun) error {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return processingRunError(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO ingestion_partial_exam_runs (
			tenant_id, study_instance_uid, processing_run_id, candidate_id, model_name,
			origin, state, complete_series, announced_series, minimum_series, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, CURRENT_TIMESTAMP)
		ON CONFLICT (processing_run_id, candidate_id, model_name) DO UPDATE
		SET origin = EXCLUDED.origin, state = EXCLUDED.state, complete_series = EXCLUDED.complete_series,
		    announced_series = EXCLUDED.announced_series, minimum_series = EXCLUDED.minimum_series,
		    created_at = CURRENT_TIMESTAMP
	`, run.TenantID, run.StudyInstanceUID, run.ProcessingRunID, run.CandidateID, run.ModelName,
		run.Origin, run.State, run.CompleteSeries, run.AnnouncedSeries, run.MinimumSeries); err != nil {
		return processingRunError(err)
	}
	return processingRunError(tx.Commit())
}

// SetPartialExamRunState moves the record of a run to a state; an empty
// state removes the record (the run is no longer one on a partial exam).
func (repository *InferenceProcessingRunRepository) SetPartialExamRunState(ctx context.Context, tenantID, processingRunID, candidateID, modelName, state string) error {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return processingRunError(err)
	}
	defer tx.Rollback()
	if state == "" {
		_, err = tx.ExecContext(ctx, `
			DELETE FROM ingestion_partial_exam_runs
			WHERE tenant_id = $1 AND processing_run_id = $2 AND candidate_id = $3 AND model_name = $4
		`, tenantID, processingRunID, candidateID, modelName)
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE ingestion_partial_exam_runs SET state = $5
			WHERE tenant_id = $1 AND processing_run_id = $2 AND candidate_id = $3 AND model_name = $4
		`, tenantID, processingRunID, candidateID, modelName, state)
	}
	if err != nil {
		return processingRunError(err)
	}
	return processingRunError(tx.Commit())
}

// ListPartialExamRuns returns the records of a candidate's model, oldest
// first, each with the status of its execution. Abandoned: the record was
// never moved on from 'claimed' within the claim lifetime (the process
// stopped before the run was sent).
func (repository *InferenceProcessingRunRepository) ListPartialExamRuns(ctx context.Context, tenantID, candidateID, modelName string) ([]types.PartialExamRun, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return nil, processingRunError(err)
	}
	defer tx.Rollback()
	runs := []types.PartialExamRun{}
	err = tx.SelectContext(ctx, &runs, `
		SELECT partial.tenant_id, partial.study_instance_uid, partial.processing_run_id, partial.candidate_id,
		       partial.model_name, partial.origin, partial.state, partial.complete_series,
		       partial.announced_series, partial.minimum_series,
		       (partial.state = 'claimed' AND partial.created_at < CURRENT_TIMESTAMP - make_interval(secs => $4)) AS abandoned,
		       COALESCE(CAST(jobs.status AS text), '') AS execution_status,
		       COALESCE(jobs.skip_reason_code, '') AS skip_reason_code
		FROM ingestion_partial_exam_runs partial
		LEFT JOIN ingestion_processing_jobs jobs
		  ON jobs.processing_run_id = partial.processing_run_id AND jobs.candidate_id = partial.candidate_id
		 AND jobs.model_name = partial.model_name AND jobs.tenant_id = partial.tenant_id
		 AND jobs.procedure_phase = 'diagnostic'
		WHERE partial.tenant_id = $1 AND partial.candidate_id = $2 AND partial.model_name = $3
		ORDER BY partial.created_at, partial.processing_run_id
	`, tenantID, candidateID, modelName, dispatchClaimLifetimeSeconds)
	return runs, processingRunError(err)
}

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
	// The clock of a candidate that was closed long ago is of no use. The
	// records of the runs are kept: they say which results are based on a
	// partial exam.
	if _, err = tx.ExecContext(ctx, `
		DELETE FROM ingestion_partial_exam_progress
		WHERE changed_at < CURRENT_TIMESTAMP - make_interval(days => $1)
	`, dispatchClaimRetentionDays); err != nil {
		return 0, processingRunError(err)
	}
	if err = tx.Commit(); err != nil {
		return 0, processingRunError(err)
	}
	return time.Duration(unchangedSeconds * float64(time.Second)), nil
}

// ListPartialExamMarks returns, for the studies given, the runs whose
// result is based on a partial exam and still stands as the model's result:
// the run was sent, its execution completed, and no later run of the exam
// that was not itself on a partial exam has a completed execution of the
// model. A run on the whole exam that is waiting, running, failed or
// cancelled changes nothing: the mark goes when a whole-exam result exists.
// A run a user asked from the viewer may be on series they picked: it is
// not taken for the whole exam (the automatic run on it always follows).
func (repository *InferenceProcessingRunRepository) ListPartialExamMarks(ctx context.Context, tenantID string, studyInstanceUIDs []string) ([]types.PartialExamMark, error) {
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return nil, processingRunError(err)
	}
	defer tx.Rollback()
	marks := []types.PartialExamMark{}
	err = tx.SelectContext(ctx, &marks, `
		SELECT partial.study_instance_uid, partial.processing_run_id, partial.candidate_id, partial.model_name,
		       partial.origin, partial.complete_series, partial.announced_series, partial.minimum_series
		FROM ingestion_partial_exam_runs partial
		JOIN ingestion_processing_runs runs
		  ON runs.id = partial.processing_run_id AND runs.tenant_id = partial.tenant_id
		JOIN ingestion_processing_jobs jobs
		  ON jobs.processing_run_id = partial.processing_run_id AND jobs.candidate_id = partial.candidate_id
		 AND jobs.model_name = partial.model_name AND jobs.tenant_id = partial.tenant_id
		 AND jobs.procedure_phase = 'diagnostic'
		WHERE partial.tenant_id = $1 AND partial.study_instance_uid = ANY($2)
		  AND partial.state = 'sent' AND jobs.status = 'completed'
		  AND NOT EXISTS (
			SELECT 1 FROM ingestion_processing_jobs whole
			JOIN ingestion_processing_runs later ON later.id = whole.processing_run_id
			WHERE whole.tenant_id = partial.tenant_id AND later.tenant_id = partial.tenant_id
			  AND later.study_instance_uid = partial.study_instance_uid
			  AND later.run_number > runs.run_number
			  AND later.run_trigger <> 'VIEWER_REQUEST'
			  AND whole.model_name = partial.model_name
			  AND whole.procedure_phase = 'diagnostic'
			  AND whole.status = 'completed'
			  AND NOT EXISTS (
				SELECT 1 FROM ingestion_partial_exam_runs other
				WHERE other.processing_run_id = whole.processing_run_id
				  AND other.candidate_id = whole.candidate_id AND other.model_name = whole.model_name))
		ORDER BY runs.run_number
	`, tenantID, pq.Array(studyInstanceUIDs))
	return marks, processingRunError(err)
}
