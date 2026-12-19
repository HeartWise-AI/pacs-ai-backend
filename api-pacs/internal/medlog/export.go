package medlog

import (
	"context"
	"errors"
	"strings"
	"time"
)

// SourceDataExport is a bulk export of model outputs (AI Predictions JSON
// Lines export for research).
const SourceDataExport = "data-export"

// OriginDataExport is the trigger code of an export event. It is not a model
// run: counts of runs leave this trigger out.
const OriginDataExport = "data-export"

// SystemDataExport codes the state of an export: started, completed or failed.
const SystemDataExport = "https://pacs-ai.co/medlog/data-export"

// RunPrefixDataExport starts the run_id of an export.
const RunPrefixDataExport = "export-"

// Export states.
const (
	ExportStarted   = "started"
	ExportCompleted = "completed"
	ExportFailed    = "failed"
)

// ExportEvent describes one export. It holds no patient identifier: the
// filters are coded values (the free-text search is only flagged as used)
// and the user is pseudonymised when the event is built.
type ExportEvent struct {
	UserID string
	// Format is the file format (jsonl).
	Format string
	// Filters are the view and filters of the export, as x-filter_<name>
	// local fields. Callers must not put identifiers in them.
	Filters        map[string]string
	SearchUsed     bool
	IncludeResults bool
	// Rows, Exams and Truncated are known when the export finishes.
	Rows      int
	Exams     int
	Truncated bool
	// CohortID, CohortKind and CohortVersion name the research cohort of a
	// cohort export (version 0: live definition).
	CohortID      string
	CohortKind    string
	CohortVersion int
}

func (event ExportEvent) source(status string) Source {
	local := map[string]any{
		"x-format":          event.Format,
		"x-include_results": event.IncludeResults,
		"x-search_used":     event.SearchUsed,
	}
	for name, value := range event.Filters {
		if value = strings.TrimSpace(value); value != "" {
			local["x-filter_"+name] = value
		}
	}
	if cohort := strings.TrimSpace(event.CohortID); cohort != "" {
		local["x-cohort_id"] = cohort
		local["x-cohort_kind"] = event.CohortKind
		local["x-cohort_version"] = event.CohortVersion
	}
	if status != ExportStarted {
		local["x-row_count"] = event.Rows
		local["x-exam_count"] = event.Exams
		local["x-truncated"] = event.Truncated
	}
	return Source{
		Source: SourceDataExport, UserID: event.UserID, RunOrigin: OriginDataExport,
		Status: status, StatusSystem: SystemDataExport, Local: local,
	}
}

// checkExport builds the event as the worker will, so a bad event is
// reported to the caller instead of being rejected later.
func checkExport(tenantID, runID string, parent *string, source Source, at time.Time) error {
	_, err := Build(OutboxRow{
		EventID: "00000000-0000-4000-8000-000000000000", TenantID: tenantID, EventType: InternalArtifact,
		RunID: runID, ParentEventID: parent, EventTime: at, Source: encodeJSON(source),
	}, time.Now())
	return err
}

// StartExport logs an export as an internal-artifact event (status started)
// under a new run_id export-<uuid>, before the first line is written, so an
// export is in the log even if the process dies while streaming.
func (r *Recorder) StartExport(ctx context.Context, tenantID string, event ExportEvent, at time.Time) (Execution, error) {
	if r == nil || r.DB == nil {
		return Execution{}, errors.New("medlog: no database")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return Execution{}, invalid("tenant_id is required")
	}
	source := event.source(ExportStarted)
	if err := checkExport(tenantID, RunPrefixDataExport+"check", nil, source, at); err != nil {
		return Execution{}, err
	}
	execution := Execution{TenantID: tenantID}
	if err := r.DB.QueryRowxContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, event_time, source)
		VALUES ($1, 'internal-artifact', $2 || gen_random_uuid()::text, $3, $4::jsonb)
		RETURNING run_id, event_id::text`, tenantID, RunPrefixDataExport, at, string(encodeJSON(source))).
		Scan(&execution.RunID, &execution.StartEventID); err != nil {
		return Execution{}, err
	}
	return execution, nil
}

// FinishExport logs the end of a started export (completed or failed) with
// its row and exam counts and whether it was truncated, as a child of the
// start event.
func (r *Recorder) FinishExport(ctx context.Context, execution Execution, event ExportEvent, status string, at time.Time) error {
	if r == nil || r.DB == nil {
		return errors.New("medlog: no database")
	}
	if execution.TenantID == "" || execution.RunID == "" || execution.StartEventID == "" {
		return invalid("export was not started")
	}
	if status != ExportCompleted && status != ExportFailed {
		return invalid("export status %q", status)
	}
	source := event.source(status)
	parent := execution.StartEventID
	if err := checkExport(execution.TenantID, execution.RunID, &parent, source, at); err != nil {
		return err
	}
	_, err := r.DB.ExecContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, event_time, source)
		VALUES ($1, 'internal-artifact', $2, $3::uuid, $4, $5::jsonb)`,
		execution.TenantID, execution.RunID, parent, at, string(encodeJSON(source)))
	return err
}
