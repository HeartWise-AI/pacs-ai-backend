// Package medlog is PACS-AI's AI usage log, modelled on MedLog
// (arXiv 2510.04033): every model execution is recorded as a short chain of
// events (inference-start → human-output, later user-feedback and outcome)
// tied together by run_id and parent_event_id.
//
// Events are written to the Postgres outbox (migration 000019) in the same
// transaction as the job they describe, then the Worker pseudonymises them
// (logredact.Pseudonym, one HMAC key per tenant), links them into a per-tenant
// SHA-256 hash chain and ships them to the Elasticsearch data stream
// medlog-events-<tenant>, whose mapping is strict.
//
// The schema is ours: MedLog's published schemas disagree with each other and
// their repositories carry no licence, so no code or schema text is reused.
// No person or patient identifier is ever stored in clear: users, studies,
// series and instances are pseudonyms; chat text and model outputs stay in
// their own stores and are only referenced.
package medlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"api-pacs/internal/logredact"
)

// SchemaVersion names the clinical document format written now. Version 1
// documents (written before triggers, feedback and model kinds were fields)
// stay valid. Deployment documents use SchemaVersion3.
const SchemaVersion = "pacs-ai-medlog/2"

// SchemaVersion1 is the first format, still accepted on read and verify.
const SchemaVersion1 = "pacs-ai-medlog/1"

// Event types.
const (
	InferenceStart   = "inference-start"
	InternalArtifact = "internal-artifact"
	HumanOutput      = "human-output"
	UserFeedback     = "user-feedback"
	Outcome          = "outcome"
	// Annotation is a PACS-AI addition to MedLog's five types: an appended
	// statement about an earlier event (its parent), such as the trigger code
	// of an event logged before triggers were a field. Events are never
	// rewritten: the hash chain would break.
	Annotation = "annotation"
)

var eventTypes = map[string]bool{
	InferenceStart: true, InternalArtifact: true, HumanOutput: true, UserFeedback: true, Outcome: true, Annotation: true,
	Deployment: true,
}

func acceptedSchemaVersion(version string) bool {
	return version == SchemaVersion || version == SchemaVersion1 || version == SchemaVersion3
}

// Code systems of the coded values.
const (
	SystemJobStatus  = "https://pacs-ai.co/medlog/job-status"
	SystemSkipReason = "https://pacs-ai.co/medlog/skip-reason"
	SystemActorType  = "https://pacs-ai.co/medlog/actor-type"
	SystemOutputRef  = "https://pacs-ai.co/medlog/study-service-job"
	SystemTrigger    = "https://pacs-ai.co/medlog/run-trigger"
	// SystemFeedbackRating codes a vote: up, down, or none for a withdrawn vote.
	SystemFeedbackRating = "https://pacs-ai.co/medlog/feedback-rating"
	SystemFeedbackReason = "https://pacs-ai.co/medlog/feedback-reason"
	SystemRaterRole      = "https://pacs-ai.co/medlog/rater-role"
	SystemToolStatus     = "https://pacs-ai.co/medlog/tool-status"
	SystemChatMessage    = "https://pacs-ai.co/medlog/chat-message"
	// SystemLLMCall names a direct call to a language model recorded by the
	// logging proxy in front of it (prompt and answer stay with the proxy).
	SystemLLMCall       = "https://pacs-ai.co/medlog/qwen-call"
	SystemModelFeedback = "https://pacs-ai.co/medlog/model-feedback"
	SystemPipelineJob   = "https://pacs-ai.co/medlog/pipeline-job"
)

// Model kinds.
var modelKinds = map[string]bool{"": true, "vision": true, "llm": true, "measurement": true, "tool": true}

// Feedback actions: a vote set for the first time, changed, or withdrawn, or
// a result accepted by writing it to the study.
var feedbackActions = map[string]bool{"set": true, "changed": true, "withdrawn": true, "accepted": true, "label-set": true, "label-removed": true}

var feedbackRatings = map[string]bool{"up": true, "down": true, "none": true}

// Target types.
const (
	TargetStudy    = "study"
	TargetSeries   = "series"
	TargetInstance = "instance"
)

// Code is a coded value: a code from a named code system.
type Code struct {
	System string `json:"system"`
	Code   string `json:"code"`
}

// Actor is who caused the event. ID is a pseudonym; system actors have none.
type Actor struct {
	Type Code   `json:"type"`
	ID   string `json:"id,omitempty"`
}

// Model names the model and its version. Kind is vision, llm, measurement or
// tool.
type Model struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Kind    string `json:"kind,omitempty"`
}

// Feedback is the content of a user-feedback event. Free text is never
// logged: HasComment says whether the rater wrote any.
type Feedback struct {
	Rating  Code   `json:"rating"`
	Reasons []Code `json:"reasons,omitempty"`
	Action  string `json:"action"`
	// Scope is "model" for a vote on a model as a whole (old votes saved
	// before votes named the rated result); empty for a vote on one result.
	Scope      string `json:"scope,omitempty"`
	RaterRole  string `json:"rater_role,omitempty"`
	HasComment bool   `json:"has_comment,omitempty"`
}

// Target is what the model looked at. IDs are pseudonyms.
type Target struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	StudyID string `json:"study_id,omitempty"`
}

// Ref points at a record kept elsewhere (a result, a chat message).
type Ref struct {
	System string `json:"system"`
	ID     string `json:"id"`
}

// Chain links the event into its tenant's hash chain.
type Chain struct {
	Seq      int64  `json:"seq"`
	PrevHash string `json:"prev_hash"`
	Hash     string `json:"hash"`
}

// Document is one event as stored in Elasticsearch.
type Document struct {
	Timestamp     string             `json:"@timestamp"`
	SchemaVersion string             `json:"schema_version"`
	EventID       string             `json:"event_id"`
	EventType     string             `json:"event_type"`
	RunID         string             `json:"run_id"`
	ParentEventID string             `json:"parent_event_id,omitempty"`
	EventTime     string             `json:"event_time"`
	ReceivedTime  string             `json:"received_time"`
	TenantID      string             `json:"tenant_id"`
	Producer      string             `json:"producer,omitempty"`
	Trigger       *Code              `json:"trigger,omitempty"`
	Actor         Actor              `json:"actor"`
	Model         *Model             `json:"model,omitempty"`
	Target        *Target            `json:"target,omitempty"`
	Modality      string             `json:"modality,omitempty"`
	Status        *Code              `json:"status,omitempty"`
	Reason        *Code              `json:"reason,omitempty"`
	OutputRef     *Ref               `json:"output_ref,omitempty"`
	Feedback      *Feedback          `json:"feedback,omitempty"`
	Deployment    *DeploymentPayload `json:"deployment,omitempty"`
	X             map[string]any     `json:"x,omitempty"`
	Chain         Chain              `json:"chain"`
}

var (
	uuidPattern  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hashPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	codePattern  = regexp.MustCompile(`^[A-Za-z0-9_.:\-]{1,64}$`)
	localPattern = regexp.MustCompile(`^x-[a-z0-9_]{1,48}$`)
)

// GenesisHash is the prev_hash of a tenant's first event.
const GenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

// maxClockSkew bounds how far in the future an event time may be.
const maxClockSkew = 5 * time.Minute

// ErrInvalid wraps every validation failure.
var ErrInvalid = errors.New("medlog: invalid event")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Validate checks a document before it is chained or accepted. It does not
// check the chain fields (see VerifyChain) nor that the parent exists, which
// the outbox's foreign key enforces.
func (d *Document) Validate(now time.Time) error {
	if !acceptedSchemaVersion(d.SchemaVersion) {
		return invalid("schema_version is not accepted")
	}
	if !uuidPattern.MatchString(d.EventID) {
		return invalid("event_id must be a lower-case UUID")
	}
	if !eventTypes[d.EventType] {
		return invalid("event_type is not accepted")
	}
	if strings.TrimSpace(d.RunID) == "" || len(d.RunID) > 128 {
		return invalid("run_id is required")
	}
	if d.EventType == Deployment {
		return d.validateDeployment(now)
	}
	if d.SchemaVersion == SchemaVersion3 {
		return invalid("schema_version %s is reserved for deployment events", SchemaVersion3)
	}
	if d.Deployment != nil {
		return invalid("deployment payload is only allowed on deployment events")
	}
	if strings.HasPrefix(d.RunID, "deploy:") {
		return invalid("deploy: run_id is reserved for deployment events")
	}
	switch {
	case d.ParentEventID != "" && !uuidPattern.MatchString(d.ParentEventID):
		return invalid("parent_event_id must be a lower-case UUID")
	case d.ParentEventID == "" && d.EventType == UserFeedback && d.Feedback != nil && d.Feedback.Scope == "model":
		if !strings.HasPrefix(d.RunID, "model:") {
			return invalid("a vote on a model needs run_id model:<model>")
		}
	case d.ParentEventID == "" && (d.EventType == UserFeedback || d.EventType == Outcome || d.EventType == Annotation):
		return invalid("%s needs parent_event_id", d.EventType)
	case d.EventType == Annotation && d.Trigger == nil:
		return invalid("an annotation states a trigger")
	case d.ParentEventID == d.EventID:
		return invalid("an event cannot be its own parent")
	}
	if strings.TrimSpace(d.TenantID) == "" {
		return invalid("tenant_id is required")
	}
	eventTime, err := time.Parse(time.RFC3339Nano, d.EventTime)
	if err != nil {
		return invalid("event_time must be RFC 3339")
	}
	if eventTime.After(now.Add(maxClockSkew)) {
		return invalid("event_time is in the future")
	}
	if _, err := time.Parse(time.RFC3339Nano, d.ReceivedTime); err != nil {
		return invalid("received_time must be RFC 3339")
	}
	if d.Timestamp != d.EventTime {
		return invalid("@timestamp must equal event_time")
	}
	if err := validCode("actor.type", &d.Actor.Type, SystemActorType); err != nil {
		return err
	}
	if d.Actor.ID != "" && !logredact.IsPseudonym(d.Actor.ID) {
		return invalid("actor.id must be a pseudonym")
	}
	if d.Model != nil && strings.TrimSpace(d.Model.Name) == "" {
		return invalid("model.name is required")
	}
	if d.Model != nil && !modelKinds[d.Model.Kind] {
		return invalid("model.kind %q", d.Model.Kind)
	}
	if d.Trigger != nil {
		if err := validCode("trigger", d.Trigger, SystemTrigger); err != nil {
			return err
		}
	}
	if d.Producer != "" && !codePattern.MatchString(d.Producer) {
		return invalid("producer %q", d.Producer)
	}
	switch {
	case d.EventType == UserFeedback && d.Feedback == nil:
		return invalid("user-feedback needs feedback")
	case d.EventType != UserFeedback && d.Feedback != nil:
		return invalid("feedback is only allowed on user-feedback")
	}
	if f := d.Feedback; f != nil {
		if err := validCode("feedback.rating", &f.Rating, SystemFeedbackRating); err != nil {
			return err
		}
		if !feedbackRatings[f.Rating.Code] {
			return invalid("feedback.rating.code %q", f.Rating.Code)
		}
		if f.Scope != "" && f.Scope != "model" {
			return invalid("feedback.scope %q", f.Scope)
		}
		if f.Scope == "model" && d.ParentEventID != "" {
			return invalid("a vote on a model has no parent")
		}
		if !feedbackActions[f.Action] {
			return invalid("feedback.action %q", f.Action)
		}
		if f.RaterRole != "" && !codePattern.MatchString(f.RaterRole) {
			return invalid("feedback.rater_role %q", f.RaterRole)
		}
		if len(f.Reasons) > 20 {
			return invalid("too many feedback reasons")
		}
		for i := range f.Reasons {
			if err := validCode("feedback.reasons", &f.Reasons[i], SystemFeedbackReason); err != nil {
				return err
			}
		}
	}
	if d.Target != nil {
		switch d.Target.Type {
		case TargetStudy, TargetSeries, TargetInstance:
		default:
			return invalid("target.type %q", d.Target.Type)
		}
		if !logredact.IsPseudonym(d.Target.ID) {
			return invalid("target.id must be a pseudonym")
		}
		if d.Target.StudyID != "" && !logredact.IsPseudonym(d.Target.StudyID) {
			return invalid("target.study_id must be a pseudonym")
		}
	}
	if d.Status != nil {
		if err := validCode("status", d.Status, ""); err != nil {
			return err
		}
	}
	if d.Reason != nil {
		if err := validCode("reason", d.Reason, ""); err != nil {
			return err
		}
	}
	if d.OutputRef != nil && (d.OutputRef.System == "" || d.OutputRef.ID == "") {
		return invalid("output_ref needs system and id")
	}
	for key := range d.X {
		if !localPattern.MatchString(key) {
			return invalid("local field %q must be x-<name>", key)
		}
	}
	return nil
}

// validateDeployment enforces the A7.1 deployment contract: no clinical
// parent/target/feedback, bounded deploy: run_id, and a typed payload.
func (d *Document) validateDeployment(now time.Time) error {
	if d.SchemaVersion != SchemaVersion3 {
		return invalid("deployment events require schema_version %s", SchemaVersion3)
	}
	if d.Deployment == nil {
		return invalid("deployment events need a deployment payload")
	}
	if len(d.X) > 0 {
		return invalid("deployment events must not set x fields")
	}
	if d.ParentEventID != "" {
		return invalid("deployment events must not set parent_event_id")
	}
	if d.Target != nil {
		return invalid("deployment events must not set a clinical target")
	}
	if d.Feedback != nil {
		return invalid("deployment events must not set feedback")
	}
	if d.OutputRef != nil {
		return invalid("deployment events must not set output_ref")
	}
	if d.Modality != "" {
		return invalid("deployment events must not set modality")
	}
	if d.Trigger != nil {
		return invalid("deployment events must not set a clinical trigger")
	}
	if !strings.HasPrefix(d.RunID, RunIDPrefixOperation) && !strings.HasPrefix(d.RunID, RunIDPrefixCorrelation) {
		return invalid("deployment run_id must use deploy:op: or deploy:corr:")
	}
	if strings.TrimSpace(d.TenantID) == "" {
		return invalid("tenant_id is required")
	}
	eventTime, err := time.Parse(time.RFC3339Nano, d.EventTime)
	if err != nil {
		return invalid("event_time must be RFC 3339")
	}
	if eventTime.After(now.Add(maxClockSkew)) {
		return invalid("event_time is in the future")
	}
	if _, err := time.Parse(time.RFC3339Nano, d.ReceivedTime); err != nil {
		return invalid("received_time must be RFC 3339")
	}
	if d.Timestamp != d.EventTime {
		return invalid("@timestamp must equal event_time")
	}
	if err := validDeploymentCode("actor.type", &d.Actor.Type, SystemActorType); err != nil {
		return err
	}
	if d.Actor.ID != "" && !logredact.IsPseudonym(d.Actor.ID) {
		return invalid("actor.id must be a pseudonym")
	}
	if d.Model != nil && strings.TrimSpace(d.Model.Name) == "" {
		return invalid("model.name is required")
	}
	if d.Model != nil && !modelKinds[d.Model.Kind] {
		return invalid("model.kind is not an allowed code")
	}
	if d.Producer != "" && !codePattern.MatchString(d.Producer) {
		return invalid("producer is invalid")
	}
	if d.Status != nil {
		if err := validDeploymentCode("status", d.Status, ""); err != nil {
			return err
		}
	}
	if d.Reason != nil {
		if err := validDeploymentCode("reason", d.Reason, ""); err != nil {
			return err
		}
	}
	if err := validateDeploymentPayload(d.Deployment); err != nil {
		return err
	}
	return assertDeploymentEnvelopeConsistency(d)
}

func validDeploymentCode(field string, code *Code, system string) error {
	if code.System == "" || !strings.HasPrefix(code.System, "https://") {
		return invalid("%s.system must be a code system URL", field)
	}
	if system != "" && code.System != system {
		return invalid("%s.system must be the expected code system", field)
	}
	if !codePattern.MatchString(code.Code) {
		return invalid("%s.code is invalid", field)
	}
	return nil
}

func validCode(field string, code *Code, system string) error {
	if code.System == "" || !strings.HasPrefix(code.System, "https://") {
		return invalid("%s.system must be a code system URL", field)
	}
	if system != "" && code.System != system {
		return invalid("%s.system must be %s", field, system)
	}
	if !codePattern.MatchString(code.Code) {
		return invalid("%s.code %q", field, code.Code)
	}
	return nil
}

// Parse decodes a document and rejects unknown fields, then validates it.
func Parse(data []byte, now time.Time) (*Document, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var document Document
	if err := decoder.Decode(&document); err != nil {
		return nil, invalid("%v", err)
	}
	if decoder.More() {
		return nil, invalid("trailing data")
	}
	if err := document.Validate(now); err != nil {
		return nil, err
	}
	return &document, nil
}

// FormatTime is the one time format of the log.
func FormatTime(value time.Time) string {
	return value.UTC().Format("2006-01-02T15:04:05.000000Z")
}
