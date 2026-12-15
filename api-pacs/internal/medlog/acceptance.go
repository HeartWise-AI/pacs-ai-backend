package medlog

import (
	"context"
	"errors"
	"strings"
	"time"

	"api-pacs/internal/logredact"
)

// SourceWriteToStudy is a model result a user wrote back to the study.
const SourceWriteToStudy = "write-to-study"

// FeedbackAccepted is the feedback action of a result the user wrote to the
// study (Write to Study): an acceptance, not a vote, so its rating is none.
const FeedbackAccepted = "accepted"

// AcceptanceDraft is one model result a user wrote to the study.
type AcceptanceDraft struct {
	// ExecutionID is the ingestion_processing_jobs.id whose result was
	// written, the run_id of that execution in the log.
	ExecutionID     string
	ProcessingRunID string
	// ModelName, ModelVersion and StudyInstanceUID describe the written
	// result; they are used when the execution has no event to parent on.
	ModelName        string
	ModelVersion     string
	StudyInstanceUID string
	// Destination is where the result went (the DICOM modality id). It only
	// keys the event's idempotency, as a pseudonym.
	Destination string
	UserID      string
	RaterRole   string
	At          time.Time
}

// RecordAcceptance logs a Write to Study as a user-feedback event with
// feedback.action "accepted", parented on the human-output the user wrote.
// When the execution has no logged output (a result older than the log), it
// is logged on the model as a whole, like a vote without an execution. The
// same execution written to the same destination is logged once.
func (r *Recorder) RecordAcceptance(ctx context.Context, tenantID string, draft AcceptanceDraft) (bool, error) {
	if r == nil || r.DB == nil {
		return false, errors.New("medlog: no database")
	}
	tenantID = strings.TrimSpace(tenantID)
	executionID := strings.TrimSpace(draft.ExecutionID)
	if tenantID == "" || (executionID == "" && strings.TrimSpace(draft.ModelName) == "") {
		return false, ErrNoRun
	}
	at := draft.At
	if at.IsZero() {
		at = time.Now()
	}
	key := "accepted:" + logredact.Pseudonym(tenantID, "write-to-study", executionID+"\n"+strings.TrimSpace(draft.Destination))
	source := Source{
		Source:           SourceWriteToStudy,
		JobID:            executionID,
		ProcessingRunID:  strings.TrimSpace(draft.ProcessingRunID),
		ModelName:        strings.TrimSpace(draft.ModelName),
		ModelVersion:     strings.TrimSpace(draft.ModelVersion),
		StudyInstanceUID: strings.TrimSpace(draft.StudyInstanceUID),
		UserID:           draft.UserID,
		Rating:           "none",
		FeedbackAction:   FeedbackAccepted,
		RaterRole:        draft.RaterRole,
	}

	tx, err := r.DB.BeginTxx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	runID, parent := "", ""
	if executionID != "" {
		job, output, err := executionOutput(ctx, tx, tenantID, executionID, at)
		switch {
		case err == nil:
			runID, parent = executionID, output
			source.ModelName, source.ModelVersion, source.Modality = job.ModelName, job.ModelVersion, job.Modality
			if job.Study != "" {
				source.StudyInstanceUID = job.Study
			}
		case errors.Is(err, ErrNoRun), errors.Is(err, ErrNoOutput):
		default:
			return false, err
		}
	}
	if runID == "" {
		if source.ModelName == "" {
			return false, ErrNoRun
		}
		runID = "model:" + source.ModelName
		source.FeedbackScope = "model"
	}
	var parentID *string
	if parent != "" {
		parentID = &parent
	}
	// Check now, not when chaining, so a bad event is reported to the caller.
	if _, err := Build(OutboxRow{
		EventID: "00000000-0000-4000-8000-000000000000", TenantID: tenantID, EventType: UserFeedback,
		RunID: runID, ParentEventID: parentID, EventTime: at, Source: encodeJSON(source),
	}, time.Now()); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, event_time, source, dedupe_key)
		VALUES ($1, 'user-feedback', $2, $3::uuid, $4, $5::jsonb, $6)
		ON CONFLICT (tenant_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
		tenantID, runID, parentID, at, string(encodeJSON(source)), key)
	if err != nil {
		return false, err
	}
	inserted, _ := result.RowsAffected()
	return inserted == 1, tx.Commit()
}
