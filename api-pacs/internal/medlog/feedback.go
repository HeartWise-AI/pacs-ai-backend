package medlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// Feedback errors: the vote is not logged and the caller counts the skip.
var (
	// ErrNoRun: the vote names no model execution of this tenant.
	ErrNoRun = errors.New("medlog: no model execution for this vote")
	// ErrNoOutput: the execution has not produced an output to rate yet.
	ErrNoOutput = errors.New("medlog: the execution has no output yet")
)

// FeedbackDraft is one model vote, set, changed or withdrawn.
type FeedbackDraft struct {
	// FeedbackID is the vote's record (Firestore model_feedbacks).
	FeedbackID string
	// ExecutionID is the rated ingestion_processing_jobs.id, the run_id of
	// the model execution in the log.
	ExecutionID     string
	ProcessingRunID string
	// StudyServiceJobID names the rated study-service job when the vote
	// names no execution (a report the drawer shows from study-service): the
	// vote joins the run that job is logged under.
	StudyServiceJobID string
	// ModelID names the rated model when the vote names no execution (old
	// votes saved before votes named the rated result): it is then logged as
	// a vote on the model as a whole.
	ModelID   string
	UserID    string
	RaterRole string
	// Rating is up, down, or none for a withdrawn vote.
	Rating string
	// Action is set, changed or withdrawn.
	Action string
	// ReasonCodes are questionnaire answer codes (questionnaire:answer),
	// never their text.
	ReasonCodes []string
	HasComment  bool
	At          time.Time
	Backfilled  bool
}

// RecordFeedback logs a model vote as a user-feedback event whose parent is
// the output the rater saw: the execution's last human-output at or before
// the vote. The same vote state is logged once (dedupe key), so a retry or a
// back-fill run again adds nothing.
func (r *Recorder) RecordFeedback(ctx context.Context, tenantID string, draft FeedbackDraft) (bool, error) {
	if r == nil || r.DB == nil {
		return false, errors.New("medlog: no database")
	}
	tenantID = strings.TrimSpace(tenantID)
	executionID := strings.TrimSpace(draft.ExecutionID)
	if tenantID == "" || strings.TrimSpace(draft.FeedbackID) == "" {
		return false, ErrNoRun
	}
	if executionID == "" && strings.TrimSpace(draft.StudyServiceJobID) == "" {
		if strings.TrimSpace(draft.ModelID) == "" {
			return false, ErrNoRun
		}
		return r.recordModelVote(ctx, tenantID, draft)
	}
	at := draft.At
	if at.IsZero() {
		at = time.Now()
	}
	tx, err := r.DB.BeginTxx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if executionID == "" {
		executionID, err = studyServiceJobRun(ctx, tx, tenantID, draft.StudyServiceJobID)
		if err != nil {
			return false, err
		}
	}
	if executionID == "" {
		if strings.TrimSpace(draft.ModelID) == "" {
			return false, ErrNoRun
		}
		_ = tx.Rollback()
		return r.recordModelVote(ctx, tenantID, draft)
	}

	job, parent, err := executionOutput(ctx, tx, tenantID, executionID, at)
	if err != nil {
		return false, err
	}
	source := Source{
		Source:           SourceModelFeedback,
		JobID:            executionID,
		ProcessingRunID:  draft.ProcessingRunID,
		ModelName:        job.ModelName,
		ModelVersion:     job.ModelVersion,
		ModelKind:        job.ModelKind,
		Modality:         job.Modality,
		StudyInstanceUID: job.Study,
		UserID:           draft.UserID,
		Rating:           draft.Rating,
		ReasonCodes:      draft.ReasonCodes,
		FeedbackAction:   draft.Action,
		RaterRole:        draft.RaterRole,
		HasComment:       draft.HasComment,
		OutputRefSystem:  SystemModelFeedback,
		OutputRefID:      draft.FeedbackID,
		Backfilled:       draft.Backfilled,
	}
	// Check now, not when chaining, so a bad vote is reported to the caller.
	if _, err := Build(OutboxRow{
		EventID: "00000000-0000-4000-8000-000000000000", TenantID: tenantID, EventType: UserFeedback,
		RunID: executionID, ParentEventID: &parent, EventTime: at, Source: encodeJSON(source),
	}, time.Now()); err != nil {
		return false, err
	}
	key := draft.FeedbackID + ":" + draft.Action + ":" + at.UTC().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, event_time, source, dedupe_key)
		VALUES ($1, 'user-feedback', $2, $3::uuid, $4, $5::jsonb, $6)
		ON CONFLICT (tenant_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
		tenantID, executionID, parent, at, string(encodeJSON(source)), key)
	if err != nil {
		return false, err
	}
	inserted, _ := result.RowsAffected()
	return inserted == 1, tx.Commit()
}

// executionJob is what the log needs of a rated model execution.
type executionJob struct {
	ModelName    string
	ModelVersion string
	ModelKind    string
	Modality     string
	Study        string
}

// StudyServiceJobExecution returns the api-pacs execution that dispatched a
// study-service job (ingestion_processing_jobs.id, its MedLog run_id), or ""
// when api-pacs did not dispatch it.
func (r *Recorder) StudyServiceJobExecution(ctx context.Context, tenantID, jobID string) (string, error) {
	if r == nil || r.DB == nil {
		return "", errors.New("medlog: no database")
	}
	tenantID, jobID = strings.TrimSpace(tenantID), strings.TrimSpace(jobID)
	if tenantID == "" || jobID == "" {
		return "", nil
	}
	var execution string
	err := r.DB.GetContext(ctx, &execution, studyServiceJobExecutionQuery, tenantID, jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return execution, err
}

// studyServiceJobExecutionQuery is the latest execution of a study-service job.
const studyServiceJobExecutionQuery = `
		SELECT id::text FROM ingestion_processing_jobs
		 WHERE tenant_id = $1 AND study_service_job_id = $2
		 ORDER BY created_at DESC LIMIT 1`

// studyServiceJobRun returns the run a study-service job is logged under:
// the api-pacs execution that dispatched it, else ss:<job> when study-service
// logged it. Empty when the job names nothing logged.
func studyServiceJobRun(ctx context.Context, tx *sqlx.Tx, tenantID, jobID string) (string, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return "", nil
	}
	var execution string
	err := tx.GetContext(ctx, &execution, studyServiceJobExecutionQuery, tenantID, jobID)
	if err == nil {
		return execution, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	run := "ss:" + jobID
	var logged bool
	if err := tx.GetContext(ctx, &logged, `
		SELECT EXISTS (SELECT 1 FROM medlog_outbox WHERE tenant_id = $1 AND run_id = $2 AND rejected_at IS NULL)`,
		tenantID, run); err != nil {
		return "", err
	}
	if logged {
		return run, nil
	}
	return "", nil
}

// loggedRun reads a run api-pacs has no job for (a direct prediction
// predict-<uuid>, a study-service run ss:<job>) from its events: the model is
// in the source until the event is chained, in the document after.
func loggedRun(ctx context.Context, tx *sqlx.Tx, tenantID, runID string) (executionJob, error) {
	var job executionJob
	err := tx.QueryRowxContext(ctx, `
		SELECT COALESCE(source->>'model_name', document#>>'{model,name}', ''),
		       COALESCE(source->>'model_version', document#>>'{model,version}', ''),
		       COALESCE(source->>'model_kind', document#>>'{model,kind}', ''),
		       COALESCE(source->>'modality', document->>'modality', ''),
		       CASE WHEN source->>'pseudonymised' = 'true' THEN '' ELSE COALESCE(source->>'study_instance_uid', '') END
		  FROM medlog_outbox
		 WHERE tenant_id = $1 AND run_id = $2 AND rejected_at IS NULL
		   AND event_type IN ('inference-start', 'human-output')
		 ORDER BY seq DESC
		 LIMIT 1`, tenantID, runID).Scan(&job.ModelName, &job.ModelVersion, &job.ModelKind, &job.Modality, &job.Study)
	if errors.Is(err, sql.ErrNoRows) {
		return job, ErrNoRun
	}
	return job, err
}

// executionOutput reads a tenant's model execution and the event the user saw
// of it: its last human-output at or before at (else its latest one).
func executionOutput(ctx context.Context, tx *sqlx.Tx, tenantID, executionID string, at time.Time) (executionJob, string, error) {
	var row struct {
		ModelName    string  `db:"model_name"`
		ModelVersion *string `db:"model_version"`
		Modality     *string `db:"modality"`
		Study        *string `db:"study_instance_uid"`
	}
	err := tx.GetContext(ctx, &row, `
		SELECT j.model_name, j.model_version, j.modality, c.study_instance_uid
		  FROM ingestion_processing_jobs j
		  LEFT JOIN ingestion_candidates c ON c.id = j.candidate_id
		 WHERE j.tenant_id = $1 AND j.id = $2`, tenantID, executionID)
	var job executionJob
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Not a job: a run api-pacs logged without one (predict-, ss:).
		if job, err = loggedRun(ctx, tx, tenantID, executionID); err != nil {
			return job, "", err
		}
	case err != nil:
		return executionJob{}, "", err
	default:
		job.ModelName = row.ModelName
		if row.ModelVersion != nil {
			job.ModelVersion = *row.ModelVersion
		}
		if row.Modality != nil {
			job.Modality = *row.Modality
		}
		if row.Study != nil {
			job.Study = *row.Study
		}
	}
	var parent string
	err = tx.GetContext(ctx, &parent, `
		SELECT event_id::text FROM medlog_outbox
		 WHERE tenant_id = $1 AND run_id = $2 AND event_type = 'human-output' AND rejected_at IS NULL
		 ORDER BY (event_time <= $3) DESC, seq DESC
		 LIMIT 1`, tenantID, executionID, at)
	if errors.Is(err, sql.ErrNoRows) {
		return job, "", ErrNoOutput
	}
	if err != nil {
		return job, "", err
	}
	return job, parent, nil
}

func encodeJSON(value any) []byte {
	raw, _ := json.Marshal(value)
	return raw
}

// recordModelVote logs a vote on a model as a whole: run_id model:<model>, no
// parent, feedback.scope "model".
func (r *Recorder) recordModelVote(ctx context.Context, tenantID string, draft FeedbackDraft) (bool, error) {
	at := draft.At
	if at.IsZero() {
		at = time.Now()
	}
	model := strings.TrimSpace(draft.ModelID)
	runID := "model:" + model
	source := Source{
		Source: SourceModelFeedback, ModelName: model, UserID: draft.UserID, Rating: draft.Rating,
		ReasonCodes: draft.ReasonCodes, FeedbackAction: draft.Action, FeedbackScope: "model",
		RaterRole: draft.RaterRole, HasComment: draft.HasComment, OutputRefSystem: SystemModelFeedback,
		OutputRefID: draft.FeedbackID, Backfilled: draft.Backfilled,
	}
	if _, err := Build(OutboxRow{
		EventID: "00000000-0000-4000-8000-000000000000", TenantID: tenantID, EventType: UserFeedback,
		RunID: runID, EventTime: at, Source: encodeJSON(source),
	}, time.Now()); err != nil {
		return false, err
	}
	key := draft.FeedbackID + ":" + draft.Action + ":" + at.UTC().Format(time.RFC3339Nano)
	result, err := r.DB.ExecContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, event_time, source, dedupe_key)
		VALUES ($1, 'user-feedback', $2, $3, $4::jsonb, $5)
		ON CONFLICT (tenant_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
		tenantID, runID, at, string(encodeJSON(source)), key)
	if err != nil {
		return false, err
	}
	inserted, _ := result.RowsAffected()
	return inserted == 1, nil
}
