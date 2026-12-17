package medlog

import (
	"encoding/json"
	"strings"
	"time"

	"api-pacs/internal/logredact"
)

// AdminIndex is the name the admin log view uses for the AI usage log.
const AdminIndex = "medlog_events"

// SearchQuery builds the Elasticsearch query of the admin log view: the
// tenant's events between from and to, newest first. Text matches an event,
// run or parent ID, an event type, a model, a status, a modality or a result
// reference as typed, and a study, series or user by its pseudonym (or the
// pseudonym itself). Text equal to the tenant ID (the view's default) matches
// every event.
func SearchQuery(tenantID, text string, from, to time.Time, size int) []byte {
	filter := []any{
		map[string]any{"term": map[string]any{"tenant_id": tenantID}},
		map[string]any{"range": map[string]any{"@timestamp": map[string]any{
			"gte": FormatTime(from), "lte": FormatTime(to),
		}}},
		// Admin AI usage search/export is clinical totals only; deployment
		// audit facts are excluded (IsClinicalEventType / ClinicalEventTypes).
		map[string]any{"bool": map[string]any{"must_not": []any{
			map[string]any{"term": map[string]any{"event_type": Deployment}},
		}}},
	}
	text = strings.TrimSpace(text)
	if text != "" && text != tenantID {
		var should []any
		for _, field := range []string{"event_id", "run_id", "parent_event_id", "event_type", "model.name", "model.version",
			"status.code", "reason.code", "modality", "output_ref.id", "actor.id", "target.id", "target.study_id"} {
			should = append(should, map[string]any{"term": map[string]any{field: text}})
		}
		pseudonyms := map[string]string{
			"target.study_id": logredact.Pseudonym(tenantID, logredact.KindStudy, text),
			"target.id":       logredact.Pseudonym(tenantID, logredact.KindSeries, text),
			"actor.id":        logredact.Pseudonym(tenantID, logredact.KindUser, text),
		}
		for field, value := range pseudonyms {
			should = append(should, map[string]any{"term": map[string]any{field: value}})
		}
		filter = append(filter, map[string]any{"bool": map[string]any{"should": should, "minimum_should_match": 1}})
	}
	body, _ := json.Marshal(map[string]any{
		"size":  size,
		"sort":  []any{map[string]any{"@timestamp": "desc"}, map[string]any{"chain.seq": "desc"}},
		"query": map[string]any{"bool": map[string]any{"filter": filter}},
	})
	return body
}

// Row is one event as the admin log view and its CSV export show it.
type Row struct {
	Timestamp     uint   `json:"timestamp" csv:"timestamp"`
	EventType     string `json:"eventType" csv:"event_type"`
	Model         string `json:"model" csv:"model"`
	ModelVersion  string `json:"modelVersion" csv:"model_version"`
	Status        string `json:"status" csv:"status"`
	Reason        string `json:"reason" csv:"reason"`
	Modality      string `json:"modality" csv:"modality"`
	RunID         string `json:"runId" csv:"run_id"`
	EventID       string `json:"eventId" csv:"event_id"`
	ParentEventID string `json:"parentEventId" csv:"parent_event_id"`
	ActorType     string `json:"actorType" csv:"actor_type"`
	ActorID       string `json:"actorPseudonym" csv:"actor_pseudonym"`
	TargetType    string `json:"targetType" csv:"target_type"`
	StudyID       string `json:"studyPseudonym" csv:"study_pseudonym"`
	OutputRef     string `json:"resultReference" csv:"result_reference"`
	Source        string `json:"source" csv:"source"`
	Trigger       string `json:"trigger" csv:"trigger"`
	ReceivedTime  string `json:"receivedTime" csv:"received_time"`
	ChainSeq      int64  `json:"chainSeq" csv:"chain_seq"`
	ChainHash     string `json:"chainHash" csv:"chain_hash"`
}

// RowOf flattens a stored document.
func RowOf(raw []byte) (Row, error) {
	var d Document
	if err := json.Unmarshal(raw, &d); err != nil {
		return Row{}, err
	}
	row := Row{
		EventType: d.EventType, RunID: d.RunID, EventID: d.EventID, ParentEventID: d.ParentEventID,
		Modality: d.Modality, ActorType: d.Actor.Type.Code, ActorID: d.Actor.ID,
		ReceivedTime: d.ReceivedTime, ChainSeq: d.Chain.Seq, ChainHash: d.Chain.Hash,
	}
	if at, err := time.Parse(time.RFC3339Nano, d.EventTime); err == nil {
		row.Timestamp = uint(at.Unix())
	}
	if d.Model != nil {
		row.Model, row.ModelVersion = d.Model.Name, d.Model.Version
	}
	if d.Status != nil {
		row.Status = d.Status.Code
	}
	if d.Reason != nil {
		row.Reason = d.Reason.Code
	}
	if d.Target != nil {
		row.TargetType, row.StudyID = d.Target.Type, d.Target.StudyID
	}
	if d.OutputRef != nil {
		row.OutputRef = d.OutputRef.ID
	}
	if value, ok := d.X["x-source"].(string); ok {
		row.Source = value
	}
	// A viewer request can now carry a more precise origin, e.g. upload-autorun.
	// Older events have only the job trigger and must remain readable.
	if d.Trigger != nil && d.Trigger.Code != "" {
		row.Trigger = d.Trigger.Code
	} else if value, ok := d.X["x-run_trigger"].(string); ok {
		row.Trigger = value
	}
	return row, nil
}
