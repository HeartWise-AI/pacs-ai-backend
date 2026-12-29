package medlog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"api-pacs/internal/logredact"
)

// Source is the raw facts of an event as the outbox holds them until the event
// is chained. It may hold identifiers in clear (Postgres already does); Build
// turns them into pseudonyms and they never leave Postgres.
type Source struct {
	Source             string   `json:"source"`
	JobID              string   `json:"job_id,omitempty"`
	ProcessingRunID    string   `json:"processing_run_id,omitempty"`
	ModelName          string   `json:"model_name,omitempty"`
	ModelVersion       string   `json:"model_version,omitempty"`
	Modality           string   `json:"modality,omitempty"`
	Status             string   `json:"status,omitempty"`
	SkipReasonCode     string   `json:"skip_reason_code,omitempty"`
	StudyServiceJobID  string   `json:"study_service_job_id,omitempty"`
	StudyInstanceUID   string   `json:"study_instance_uid,omitempty"`
	SeriesInstanceUIDs []string `json:"series_instance_uids,omitempty"`
	RequestedByUserID  string   `json:"requested_by_user_id,omitempty"`
	UserID             string   `json:"user_id,omitempty"`
	RunTrigger         string   `json:"run_trigger,omitempty"`
	ContainerName      string   `json:"container_name,omitempty"`
	Backfilled         bool     `json:"backfilled,omitempty"`

	// ProcedurePhase is the procedure phase of an execution of another phase
	// than the diagnostic one (post_pci): absent for a diagnostic run.
	ProcedurePhase string `json:"procedure_phase,omitempty"`

	// RunOrigin says what started a run more precisely than RunTrigger
	// (upload-autorun, wake-run, reprocess-batch, chat-agent, remote-api...).
	RunOrigin string `json:"run_origin,omitempty"`
	// Producer is the service that wrote the event (api-pacs when empty).
	Producer  string `json:"producer,omitempty"`
	ModelKind string `json:"model_kind,omitempty"`
	// StatusSystem overrides the job-status code system (tool-status...).
	StatusSystem string `json:"status_system,omitempty"`
	// OutputRefSystem and OutputRefID reference the output kept elsewhere
	// (a chat message, a pipeline job, a feedback record).
	OutputRefSystem string `json:"output_ref_system,omitempty"`
	OutputRefID     string `json:"output_ref_id,omitempty"`
	// Feedback.
	Rating         string   `json:"rating,omitempty"`
	ReasonCodes    []string `json:"reason_codes,omitempty"`
	FeedbackAction string   `json:"feedback_action,omitempty"`
	FeedbackScope  string   `json:"feedback_scope,omitempty"`
	RaterRole      string   `json:"rater_role,omitempty"`
	HasComment     bool     `json:"has_comment,omitempty"`
	// Local fields sent by another service, already checked by the intake.
	Local map[string]any `json:"local,omitempty"`
	// Pseudonymised says the user, study and series identifiers are already
	// pseudonyms: the source of a requeued event (see setAsideFacts).
	Pseudonymised bool `json:"pseudonymised,omitempty"`
}

// ProducerAPIPacs is the producer of the events api-pacs writes itself.
const ProducerAPIPacs = "api-pacs"

// Source kinds.
const (
	SourceIngestionJob  = "ingestion-job"
	SourceDirectPredict = "direct-predict"
	SourceModelFeedback = "model-feedback"
	SourceChat          = "chat"
	SourceStudyService  = "study-service"
	SourceAnnotation    = "annotation"
	// SourceInferenceGateway is a model call made through the internal
	// inference gateway, on behalf of another service's run.
	SourceInferenceGateway = "inference-gateway"
)

// OriginGatewayCall is the trigger of a gateway call. Such a call is a child
// of the run it serves (a study-service job), not a run of its own: counts of
// runs leave this trigger out.
const OriginGatewayCall = "gateway-call"

// TriggerCode is the coded trigger of a run: the run origin when one was
// recorded, else the run trigger, else what the source implies.
func TriggerCode(runTrigger, runOrigin, source string) string {
	if origin := strings.TrimSpace(runOrigin); origin != "" {
		return origin
	}
	switch runTrigger {
	case "AUTO":
		return "auto-screening"
	case "MANUAL_REPROCESS":
		return "reprocess"
	case "VIEWER_REQUEST":
		return "viewer-request"
	case "LEGACY_IMPORT":
		return "legacy-import"
	}
	switch source {
	case SourceDirectPredict:
		return "direct-predict"
	case SourceChat:
		return "chat-turn"
	}
	return ""
}

// Run origins a viewer claims in its run request (api-pacs checks what it can).
const (
	// OriginUploadAutorun is a run started by the drop-to-analyse upload, on a
	// study api-pacs found in the tenant's live uploads.
	OriginUploadAutorun = "upload-autorun"
	// OriginWakeRun is a run started after waking a sleeping model. No server
	// record says so: it is logged with x-origin_source "client".
	OriginWakeRun = "wake-run"
	// OriginClaimedUploadAutorun is stored when a viewer claimed
	// upload-autorun for a study that is not a live upload of its tenant: the
	// run is logged as viewer-request with x-client_origin upload-autorun.
	OriginClaimedUploadAutorun = "client-upload-autorun"
)

// viewerClaim returns the origin to log for a viewer run and marks in x what
// only the client said.
func viewerClaim(x map[string]any, origin string) string {
	switch strings.TrimSpace(origin) {
	case OriginWakeRun:
		x["x-origin_source"] = "client"
	case OriginClaimedUploadAutorun:
		x["x-origin_source"] = "client"
		x["x-client_origin"] = OriginUploadAutorun
		return "viewer-request"
	}
	return origin
}

// reasonCode keeps a reason code that fits the code pattern and hashes one
// that does not, so a free-text label never reaches the log.
func reasonCode(value string) string {
	value = strings.TrimSpace(value)
	if codePattern.MatchString(value) {
		return value
	}
	return "h-" + shortHash(value)
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

// OutboxRow is one unchained outbox row.
type OutboxRow struct {
	Seq           int64     `db:"seq"`
	EventID       string    `db:"event_id"`
	TenantID      string    `db:"tenant_id"`
	EventType     string    `db:"event_type"`
	RunID         string    `db:"run_id"`
	ParentEventID *string   `db:"parent_event_id"`
	EventTime     time.Time `db:"event_time"`
	Source        []byte    `db:"source"`
}

// Build turns an outbox row into a document, without its chain fields.
func Build(row OutboxRow, received time.Time) (*Document, error) {
	var source Source
	if len(row.Source) > 0 {
		if err := json.Unmarshal(row.Source, &source); err != nil {
			// The decoder's message can quote the source; this error is stored.
			return nil, invalid("unreadable source")
		}
	}
	tenant := row.TenantID
	pseudonym := logredact.Pseudonym
	if source.Pseudonymised {
		pseudonym = func(_, _, value string) string { return value }
	}
	eventTime := FormatTime(row.EventTime)
	document := &Document{
		Timestamp:     eventTime,
		SchemaVersion: SchemaVersion,
		EventID:       strings.ToLower(row.EventID),
		EventType:     row.EventType,
		RunID:         row.RunID,
		EventTime:     eventTime,
		ReceivedTime:  FormatTime(received),
		TenantID:      tenant,
		Actor:         Actor{Type: Code{System: SystemActorType, Code: "system"}},
		Modality:      source.Modality,
		X:             map[string]any{},
	}
	if row.ParentEventID != nil {
		document.ParentEventID = strings.ToLower(*row.ParentEventID)
	}
	user := source.RequestedByUserID
	if user == "" {
		user = source.UserID
	}
	if user != "" {
		document.Actor = Actor{
			Type: Code{System: SystemActorType, Code: "user"},
			ID:   pseudonym(tenant, logredact.KindUser, user),
		}
	}
	if source.ModelName != "" {
		document.Model = &Model{Name: source.ModelName, Version: source.ModelVersion, Kind: source.ModelKind}
		if document.Model.Kind == "" && (source.Source == SourceIngestionJob || source.Source == SourceDirectPredict || source.Source == SourceInferenceGateway) {
			document.Model.Kind = "vision"
		}
	}
	// Every new event names its producer; api-pacs when the source names none.
	// Stored events are never rebuilt (the chain hash covers the stored bytes),
	// so events chained before this field was set keep no producer.
	document.Producer = ProducerAPIPacs
	if producer := strings.TrimSpace(source.Producer); producer != "" {
		document.Producer = producer
	}
	runOrigin := source.RunOrigin
	if source.Source == SourceIngestionJob {
		runOrigin = viewerClaim(document.X, runOrigin)
	}
	if code := TriggerCode(source.RunTrigger, runOrigin, source.Source); code != "" && row.EventType != UserFeedback {
		document.Trigger = &Code{System: SystemTrigger, Code: code}
	}
	if source.StudyInstanceUID != "" {
		study := pseudonym(tenant, logredact.KindStudy, source.StudyInstanceUID)
		document.Target = &Target{Type: TargetStudy, ID: study, StudyID: study}
		if len(source.SeriesInstanceUIDs) == 1 {
			document.Target.Type = TargetSeries
			document.Target.ID = pseudonym(tenant, logredact.KindSeries, source.SeriesInstanceUIDs[0])
		}
	}
	if source.Status != "" && row.EventType != UserFeedback {
		system := SystemJobStatus
		if source.StatusSystem != "" {
			system = source.StatusSystem
		}
		document.Status = &Code{System: system, Code: source.Status}
	}
	if row.EventType == UserFeedback {
		feedback := &Feedback{
			Rating:     Code{System: SystemFeedbackRating, Code: source.Rating},
			Action:     source.FeedbackAction,
			Scope:      source.FeedbackScope,
			RaterRole:  source.RaterRole,
			HasComment: source.HasComment,
		}
		for _, reason := range source.ReasonCodes {
			if strings.TrimSpace(reason) != "" {
				feedback.Reasons = append(feedback.Reasons, Code{System: SystemFeedbackReason, Code: reasonCode(reason)})
			}
		}
		document.Feedback = feedback
	}
	if source.OutputRefSystem != "" && source.OutputRefID != "" {
		document.OutputRef = &Ref{System: source.OutputRefSystem, ID: source.OutputRefID}
	} else if row.EventType == HumanOutput && source.StudyServiceJobID != "" && source.Status == "completed" {
		document.OutputRef = &Ref{System: SystemOutputRef, ID: source.StudyServiceJobID}
	}
	if row.EventType == HumanOutput && source.SkipReasonCode != "" {
		document.Reason = &Code{System: SystemSkipReason, Code: reasonCode(source.SkipReasonCode)}
	}
	setLocal(document.X, "x-source", source.Source)
	setLocal(document.X, "x-processing_run_id", source.ProcessingRunID)
	setLocal(document.X, "x-run_trigger", source.RunTrigger)
	setLocal(document.X, "x-procedure_phase", source.ProcedurePhase)
	setLocal(document.X, "x-container", source.ContainerName)
	if source.Backfilled {
		document.X["x-backfilled"] = true
	}
	for key, value := range source.Local {
		document.X[key] = value
	}
	if n := len(source.SeriesInstanceUIDs); n > 0 {
		document.X["x-series_count"] = n
	}
	if len(document.X) == 0 {
		document.X = nil
	}
	if err := document.Validate(received); err != nil {
		return nil, fmt.Errorf("event %s: %w", row.EventID, err)
	}
	return document, nil
}

func setLocal(x map[string]any, key, value string) {
	if value != "" {
		x[key] = value
	}
}
