package medlog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// IntakeEvent is one event another service (cardio-agent, study-service)
// sends to api-pacs. Identifiers are sent raw and pseudonymised here, so the
// pseudonym key never leaves api-pacs. No free text is accepted: chat text,
// comments and model outputs stay in their own stores and are referenced.
type IntakeEvent struct {
	EventID            string          `json:"event_id"`
	EventType          string          `json:"event_type"`
	RunID              string          `json:"run_id"`
	Parent             *IntakeParent   `json:"parent,omitempty"`
	EventTime          string          `json:"event_time"`
	TenantID           string          `json:"tenant_id"`
	UserID             string          `json:"user_id,omitempty"`
	StudyInstanceUID   string          `json:"study_instance_uid,omitempty"`
	SeriesInstanceUIDs []string        `json:"series_instance_uids,omitempty"`
	Model              *Model          `json:"model,omitempty"`
	Trigger            string          `json:"trigger,omitempty"`
	Status             *Code           `json:"status,omitempty"`
	Reason             string          `json:"reason,omitempty"`
	Feedback           *IntakeFeedback `json:"feedback,omitempty"`
	OutputRef          *Ref            `json:"output_ref,omitempty"`
	// StudyServiceJobID names the study-service job of a model execution; an
	// execution api-pacs already logs under its own job is dropped.
	StudyServiceJobID string         `json:"study_service_job_id,omitempty"`
	X                 map[string]any `json:"x,omitempty"`
}

// IntakeParent names the parent by event_id, or as the latest event of a
// type in a run.
type IntakeParent struct {
	EventID   string `json:"event_id,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	EventType string `json:"event_type,omitempty"`
}

// IntakeFeedback is a vote sent by another service (chat thumbs).
type IntakeFeedback struct {
	Rating     string   `json:"rating"`
	Reasons    []string `json:"reasons,omitempty"`
	Action     string   `json:"action"`
	RaterRole  string   `json:"rater_role,omitempty"`
	HasComment bool     `json:"has_comment,omitempty"`
}

// IntakeResult is the outcome of one event: created, replayed (sent before
// with the same content) or skipped (already logged by api-pacs).
type IntakeResult struct {
	EventID string `json:"event_id"`
	Outcome string `json:"outcome"`
}

// Intake errors, mapped to HTTP statuses by the handler.
var (
	ErrIntakeInvalid   = errors.New("invalid")
	ErrIntakeForbidden = errors.New("forbidden")
	ErrIntakeConflict  = errors.New("event_id_conflict")
	ErrParentPending   = errors.New("parent_pending")
)

// IntakeError reports which event failed and why.
type IntakeError struct {
	Index  int
	Kind   error
	Detail string
}

func (e *IntakeError) Error() string {
	return fmt.Sprintf("event %d: %s: %s", e.Index, e.Kind, e.Detail)
}

func (e *IntakeError) Unwrap() error { return e.Kind }

// Producers and the run_id prefixes each may create. Feedback and outcome
// events may name another producer's run, through their parent.
var producerRunPrefixes = map[string][]string{
	"cardio-agent":  {"chat-", "llm-"},
	"study-service": {"ss:", "eph-", "pre-"},
}

var producerSources = map[string]string{
	"cardio-agent":  SourceChat,
	"study-service": SourceStudyService,
}

// Code systems another service may use.
var intakeStatusSystems = map[string]bool{SystemJobStatus: true, SystemToolStatus: true}
var intakeRefSystems = map[string]bool{SystemChatMessage: true, SystemPipelineJob: true, SystemOutputRef: true, SystemLLMCall: true}

// Bounds of one intake request.
const (
	MaxIntakeEvents   = 200
	maxIntakeAge      = 400 * 24 * time.Hour
	maxLocalFields    = 20
	maxLocalStringLen = 200
)

// Intake accepts events from other services into the outbox.
type Intake struct {
	DB  *sqlx.DB
	Now func() time.Time
}

// Accept validates and stores a batch in one transaction: either every event
// is stored (or replayed, or skipped) or none is.
func (in *Intake) Accept(ctx context.Context, producer string, events []IntakeEvent) ([]IntakeResult, error) {
	prefixes, ok := producerRunPrefixes[producer]
	if !ok {
		return nil, &IntakeError{Kind: ErrIntakeForbidden, Detail: "unknown producer"}
	}
	if len(events) == 0 || len(events) > MaxIntakeEvents {
		return nil, &IntakeError{Kind: ErrIntakeInvalid, Detail: fmt.Sprintf("send 1 to %d events", MaxIntakeEvents)}
	}
	now := time.Now()
	if in.Now != nil {
		now = in.Now()
	}
	tx, err := in.DB.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	results := make([]IntakeResult, 0, len(events))
	for i, event := range events {
		outcome, err := in.accept(ctx, tx, producer, prefixes, event, now)
		if err != nil {
			var intakeErr *IntakeError
			if errors.As(err, &intakeErr) {
				intakeErr.Index = i
				return nil, intakeErr
			}
			return nil, err
		}
		results = append(results, IntakeResult{EventID: strings.ToLower(event.EventID), Outcome: outcome})
	}
	return results, tx.Commit()
}

func bad(kind error, format string, args ...any) error {
	return &IntakeError{Kind: kind, Detail: fmt.Sprintf(format, args...)}
}

func (in *Intake) accept(ctx context.Context, tx *sqlx.Tx, producer string, prefixes []string, event IntakeEvent, now time.Time) (string, error) {
	eventID := strings.ToLower(strings.TrimSpace(event.EventID))
	if !uuidPattern.MatchString(eventID) {
		return "", bad(ErrIntakeInvalid, "event_id must be a UUID")
	}
	tenant := strings.TrimSpace(event.TenantID)
	if tenant == "" {
		return "", bad(ErrIntakeInvalid, "tenant_id is required")
	}
	if err := rejectDeploymentIntake(event); err != nil {
		return "", err
	}
	runID := strings.TrimSpace(event.RunID)
	ownRun := false
	for _, prefix := range prefixes {
		if strings.HasPrefix(runID, prefix) {
			ownRun = true
		}
	}
	crossRun := event.EventType == UserFeedback || event.EventType == Outcome
	if !ownRun && !crossRun {
		return "", bad(ErrIntakeForbidden, "run_id must start with %v", prefixes)
	}
	eventTime, err := time.Parse(time.RFC3339Nano, event.EventTime)
	if err != nil {
		return "", bad(ErrIntakeInvalid, "event_time must be RFC 3339")
	}
	if eventTime.After(now.Add(maxClockSkew)) || eventTime.Before(now.Add(-maxIntakeAge)) {
		return "", bad(ErrIntakeInvalid, "event_time out of range")
	}
	if event.Status != nil && !intakeStatusSystems[event.Status.System] {
		return "", bad(ErrIntakeInvalid, "status.system not allowed")
	}
	if event.OutputRef != nil && !intakeRefSystems[event.OutputRef.System] {
		return "", bad(ErrIntakeInvalid, "output_ref.system not allowed")
	}
	local, err := intakeLocal(event.X)
	if err != nil {
		return "", err
	}

	// An execution api-pacs logs under its own job is not logged twice.
	if job := strings.TrimSpace(event.StudyServiceJobID); job != "" && (event.EventType == InferenceStart || event.EventType == HumanOutput) {
		var known bool
		if err := tx.GetContext(ctx, &known, `SELECT EXISTS (SELECT 1 FROM ingestion_processing_jobs WHERE tenant_id = $1 AND study_service_job_id = $2)`, tenant, job); err != nil {
			return "", err
		}
		if known {
			return "skipped", nil
		}
	}

	var parentID *string
	if event.Parent != nil {
		id, err := resolveParent(ctx, tx, tenant, runID, event.EventType, *event.Parent)
		if err != nil {
			return "", err
		}
		parentID = &id
	}

	source := Source{
		Source:             producerSources[producer],
		Producer:           producer,
		UserID:             event.UserID,
		StudyInstanceUID:   event.StudyInstanceUID,
		SeriesInstanceUIDs: event.SeriesInstanceUIDs,
		RunOrigin:          event.Trigger,
		SkipReasonCode:     event.Reason,
		Local:              local,
	}
	if event.Model != nil {
		source.ModelName, source.ModelVersion, source.ModelKind = event.Model.Name, event.Model.Version, event.Model.Kind
	}
	if event.Status != nil {
		source.Status, source.StatusSystem = event.Status.Code, event.Status.System
	}
	if event.OutputRef != nil {
		source.OutputRefSystem, source.OutputRefID = event.OutputRef.System, event.OutputRef.ID
	}
	if f := event.Feedback; f != nil {
		source.Rating, source.ReasonCodes, source.FeedbackAction, source.RaterRole, source.HasComment =
			f.Rating, f.Reasons, f.Action, f.RaterRole, f.HasComment
	}
	sourceJSON := encodeJSON(source)
	if _, err := Build(OutboxRow{
		EventID: eventID, TenantID: tenant, EventType: event.EventType, RunID: runID,
		ParentEventID: parentID, EventTime: eventTime, Source: sourceJSON,
	}, now); err != nil {
		return "", bad(ErrIntakeInvalid, "%v", err)
	}

	digestSum := sha256.Sum256(encodeJSON(event))
	digest := hex.EncodeToString(digestSum[:])
	var seq int64
	err = tx.GetContext(ctx, &seq, `
		INSERT INTO medlog_outbox (event_id, tenant_id, event_type, run_id, parent_event_id, event_time, source, producer, request_digest)
		VALUES ($1::uuid, $2, $3, $4, $5::uuid, $6, $7::jsonb, $8, $9)
		ON CONFLICT (event_id) DO NOTHING
		RETURNING seq`, eventID, tenant, event.EventType, runID, parentID, eventTime, string(sourceJSON), producer, digest)
	if err == nil {
		return "created", nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var stored sql.NullString
	if err := tx.GetContext(ctx, &stored, `SELECT request_digest FROM medlog_outbox WHERE event_id = $1::uuid`, eventID); err != nil {
		return "", err
	}
	if stored.Valid && stored.String == digest {
		return "replayed", nil
	}
	return "", bad(ErrIntakeConflict, "event_id already used for another event")
}

func resolveParent(ctx context.Context, tx *sqlx.Tx, tenant, runID, eventType string, parent IntakeParent) (string, error) {
	var row struct {
		EventID string `db:"event_id"`
		Tenant  string `db:"tenant_id"`
		RunID   string `db:"run_id"`
		Type    string `db:"event_type"`
		Reject  bool   `db:"rejected"`
	}
	var err error
	switch {
	case parent.EventID != "":
		err = tx.GetContext(ctx, &row, `SELECT event_id::text AS event_id, tenant_id, run_id, event_type, rejected_at IS NOT NULL AS rejected
			FROM medlog_outbox WHERE event_id = $1::uuid`, strings.ToLower(parent.EventID))
	case parent.RunID != "" && parent.EventType != "":
		err = tx.GetContext(ctx, &row, `SELECT event_id::text AS event_id, tenant_id, run_id, event_type, rejected_at IS NOT NULL AS rejected
			FROM medlog_outbox WHERE tenant_id = $1 AND run_id = $2 AND event_type = $3 ORDER BY seq DESC LIMIT 1`,
			tenant, parent.RunID, parent.EventType)
	default:
		return "", bad(ErrIntakeInvalid, "parent needs event_id, or run_id and event_type")
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", bad(ErrParentPending, "parent not logged yet")
	}
	if err != nil {
		if strings.Contains(err.Error(), "invalid input syntax for type uuid") {
			return "", bad(ErrIntakeInvalid, "parent.event_id must be a UUID")
		}
		return "", err
	}
	if row.Tenant != tenant {
		return "", bad(ErrParentPending, "parent not logged yet")
	}
	if row.Reject {
		return "", bad(ErrIntakeInvalid, "parent was set aside")
	}
	if (eventType == UserFeedback || eventType == Outcome) && row.RunID != runID {
		return "", bad(ErrIntakeInvalid, "feedback run_id must equal its parent's")
	}
	return row.EventID, nil
}

// intakeLocal keeps x-* fields with short scalar values.
func intakeLocal(fields map[string]any) (map[string]any, error) {
	if len(fields) > maxLocalFields {
		return nil, bad(ErrIntakeInvalid, "too many x fields")
	}
	out := make(map[string]any, len(fields))
	for key, value := range fields {
		if !localPattern.MatchString(key) || key == "x-source" || key == "x-backfilled" && value != true {
			return nil, bad(ErrIntakeInvalid, "x field %q", key)
		}
		// Reject backend-owned activation/deployment provenance from remote intake.
		if strings.HasPrefix(key, "x-deployment") || strings.HasPrefix(key, "x-activation_") ||
			key == "x-operation_id" || key == "x-operation_seq" || key == "x-correlation_id" ||
			key == "x-registration_id" || key == "x-image_digest" || key == "x-generation" ||
			key == "x-catalog_version_id" || key == "x-restored_from_activation_id" ||
			key == "x-fact_kind" || key == "x-site_id" {
			return nil, bad(ErrIntakeForbidden, "deployment fields are not accepted from remote intake")
		}
		switch v := value.(type) {
		case string:
			if len(v) > maxLocalStringLen {
				return nil, bad(ErrIntakeInvalid, "x field %q too long", key)
			}
		case float64, bool:
		default:
			return nil, bad(ErrIntakeInvalid, "x field %q must be a string, number or boolean", key)
		}
		out[key] = value
	}
	return out, nil
}

// rejectDeploymentIntake refuses forged deployment facts from remote services.
func rejectDeploymentIntake(event IntakeEvent) error {
	if event.EventType == Deployment {
		return bad(ErrIntakeForbidden, "deployment events are not accepted from remote intake")
	}
	if strings.HasPrefix(strings.TrimSpace(event.RunID), "deploy:") {
		return bad(ErrIntakeForbidden, "deploy: run_id is reserved for internal deployment facts")
	}
	return nil
}

// DecodeIntake decodes {"events": [...]} strictly (unknown fields rejected).
func DecodeIntake(body []byte) ([]IntakeEvent, error) {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	var request struct {
		Events []IntakeEvent `json:"events"`
	}
	if err := decoder.Decode(&request); err != nil {
		return nil, bad(ErrIntakeInvalid, "%v", err)
	}
	if decoder.More() {
		return nil, bad(ErrIntakeInvalid, "trailing data")
	}
	return request.Events, nil
}
