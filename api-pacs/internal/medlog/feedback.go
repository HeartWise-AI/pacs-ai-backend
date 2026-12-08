package medlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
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
	UserID          string
	RaterRole       string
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
	if tenantID == "" || executionID == "" || strings.TrimSpace(draft.FeedbackID) == "" {
		return false, ErrNoRun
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

	var job struct {
		ModelName    string  `db:"model_name"`
		ModelVersion *string `db:"model_version"`
		Modality     *string `db:"modality"`
		Study        *string `db:"study_instance_uid"`
	}
	err = tx.GetContext(ctx, &job, `
		SELECT j.model_name, j.model_version, j.modality, c.study_instance_uid
		  FROM ingestion_processing_jobs j
		  LEFT JOIN ingestion_candidates c ON c.id = j.candidate_id
		 WHERE j.tenant_id = $1 AND j.id = $2`, tenantID, executionID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNoRun
	}
	if err != nil {
		return false, err
	}
	var parent string
	err = tx.GetContext(ctx, &parent, `
		SELECT event_id::text FROM medlog_outbox
		 WHERE tenant_id = $1 AND run_id = $2 AND event_type = 'human-output'
		 ORDER BY (event_time <= $3) DESC, seq DESC
		 LIMIT 1`, tenantID, executionID, at)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNoOutput
	}
	if err != nil {
		return false, err
	}
	source := Source{
		Source:          SourceModelFeedback,
		JobID:           executionID,
		ProcessingRunID: draft.ProcessingRunID,
		ModelName:       job.ModelName,
		UserID:          draft.UserID,
		Rating:          draft.Rating,
		ReasonCodes:     draft.ReasonCodes,
		FeedbackAction:  draft.Action,
		RaterRole:       draft.RaterRole,
		HasComment:      draft.HasComment,
		OutputRefSystem: SystemModelFeedback,
		OutputRefID:     draft.FeedbackID,
		Backfilled:      draft.Backfilled,
	}
	if job.ModelVersion != nil {
		source.ModelVersion = *job.ModelVersion
	}
	if job.Modality != nil {
		source.Modality = *job.Modality
	}
	if job.Study != nil {
		source.StudyInstanceUID = *job.Study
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

func encodeJSON(value any) []byte {
	raw, _ := json.Marshal(value)
	return raw
}
