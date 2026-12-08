package medlog

import (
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
}

// Source kinds.
const (
	SourceIngestionJob  = "ingestion-job"
	SourceDirectPredict = "direct-predict"
)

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
			return nil, invalid("unreadable source: %v", err)
		}
	}
	tenant := row.TenantID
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
			ID:   logredact.Pseudonym(tenant, logredact.KindUser, user),
		}
	}
	if source.ModelName != "" {
		document.Model = &Model{Name: source.ModelName, Version: source.ModelVersion}
	}
	if source.StudyInstanceUID != "" {
		study := logredact.Pseudonym(tenant, logredact.KindStudy, source.StudyInstanceUID)
		document.Target = &Target{Type: TargetStudy, ID: study, StudyID: study}
		if len(source.SeriesInstanceUIDs) == 1 {
			document.Target.Type = TargetSeries
			document.Target.ID = logredact.Pseudonym(tenant, logredact.KindSeries, source.SeriesInstanceUIDs[0])
		}
	}
	if source.Status != "" {
		document.Status = &Code{System: SystemJobStatus, Code: source.Status}
	}
	if row.EventType == HumanOutput {
		if source.SkipReasonCode != "" {
			document.Reason = &Code{System: SystemSkipReason, Code: source.SkipReasonCode}
		}
		if source.StudyServiceJobID != "" && source.Status == "completed" {
			document.OutputRef = &Ref{System: SystemOutputRef, ID: source.StudyServiceJobID}
		}
	}
	setLocal(document.X, "x-source", source.Source)
	setLocal(document.X, "x-processing_run_id", source.ProcessingRunID)
	setLocal(document.X, "x-run_trigger", source.RunTrigger)
	setLocal(document.X, "x-container", source.ContainerName)
	if source.Backfilled {
		document.X["x-backfilled"] = true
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
