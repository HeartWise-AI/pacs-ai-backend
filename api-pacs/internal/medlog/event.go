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

// SchemaVersion names this document format.
const SchemaVersion = "pacs-ai-medlog/1"

// Event types.
const (
	InferenceStart   = "inference-start"
	InternalArtifact = "internal-artifact"
	HumanOutput      = "human-output"
	UserFeedback     = "user-feedback"
	Outcome          = "outcome"
)

var eventTypes = map[string]bool{
	InferenceStart: true, InternalArtifact: true, HumanOutput: true, UserFeedback: true, Outcome: true,
}

// Code systems of the coded values.
const (
	SystemJobStatus  = "https://pacs-ai.co/medlog/job-status"
	SystemSkipReason = "https://pacs-ai.co/medlog/skip-reason"
	SystemActorType  = "https://pacs-ai.co/medlog/actor-type"
	SystemOutputRef  = "https://pacs-ai.co/medlog/study-service-job"
	SystemTrigger    = "https://pacs-ai.co/medlog/run-trigger"
)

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

// Model names the model and its version.
type Model struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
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
	Timestamp     string         `json:"@timestamp"`
	SchemaVersion string         `json:"schema_version"`
	EventID       string         `json:"event_id"`
	EventType     string         `json:"event_type"`
	RunID         string         `json:"run_id"`
	ParentEventID string         `json:"parent_event_id,omitempty"`
	EventTime     string         `json:"event_time"`
	ReceivedTime  string         `json:"received_time"`
	TenantID      string         `json:"tenant_id"`
	Actor         Actor          `json:"actor"`
	Model         *Model         `json:"model,omitempty"`
	Target        *Target        `json:"target,omitempty"`
	Modality      string         `json:"modality,omitempty"`
	Status        *Code          `json:"status,omitempty"`
	Reason        *Code          `json:"reason,omitempty"`
	OutputRef     *Ref           `json:"output_ref,omitempty"`
	X             map[string]any `json:"x,omitempty"`
	Chain         Chain          `json:"chain"`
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
	if d.SchemaVersion != SchemaVersion {
		return invalid("schema_version %q", d.SchemaVersion)
	}
	if !uuidPattern.MatchString(d.EventID) {
		return invalid("event_id must be a lower-case UUID")
	}
	if !eventTypes[d.EventType] {
		return invalid("event_type %q", d.EventType)
	}
	if strings.TrimSpace(d.RunID) == "" || len(d.RunID) > 128 {
		return invalid("run_id is required")
	}
	switch {
	case d.ParentEventID != "" && !uuidPattern.MatchString(d.ParentEventID):
		return invalid("parent_event_id must be a lower-case UUID")
	case d.ParentEventID == "" && (d.EventType == UserFeedback || d.EventType == Outcome):
		return invalid("%s needs parent_event_id", d.EventType)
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
