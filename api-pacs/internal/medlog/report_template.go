package medlog

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// SourceReportTemplate is a change to a report template. It is not a model run.
const (
	SourceReportTemplate    = "report-template"
	OriginReportTemplate    = "report-template"
	SystemReportTemplate    = "https://pacs-ai.co/medlog/report-template"
	RunPrefixReportTemplate = "report-template-"
)

// Report template actions.
const (
	TemplateCreated  = "created"
	TemplateUpdated  = "updated"
	TemplateDeleted  = "deleted"
	TemplateShared   = "shared"
	TemplateUnshared = "unshared"
)

// ReportTemplateEvent describes one change to a report template: which one, what
// and by whom (pseudonymised when the event is built), never its text.
type ReportTemplateEvent struct {
	UserID     string
	TemplateID string
	Action     string
	Version    int
}

// LogReportTemplateIn writes the event with exec, inside the transaction of the
// change, so both are kept or neither is.
func (r *Recorder) LogReportTemplateIn(ctx context.Context, exec sqlx.ExecerContext, tenantID string, event ReportTemplateEvent, at time.Time) error {
	if exec == nil {
		return errors.New("medlog: no database")
	}
	tenantID, templateID := strings.TrimSpace(tenantID), strings.TrimSpace(event.TemplateID)
	if tenantID == "" || templateID == "" {
		return invalid("tenant_id and template_id are required")
	}
	switch event.Action {
	case TemplateCreated, TemplateUpdated, TemplateDeleted, TemplateShared, TemplateUnshared:
	default:
		return invalid("report template action %q", event.Action)
	}
	source := Source{
		Source: SourceReportTemplate, UserID: event.UserID, RunOrigin: OriginReportTemplate,
		Status: event.Action, StatusSystem: SystemReportTemplate,
		Local: map[string]any{"x-template_id": templateID, "x-template_version": event.Version},
	}
	runID := RunPrefixReportTemplate + templateID
	if err := checkExport(tenantID, runID, nil, source, at); err != nil {
		return err
	}
	_, err := exec.ExecContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, event_time, source)
		VALUES ($1, 'internal-artifact', $2, $3, $4::jsonb)`,
		tenantID, runID, at, string(encodeJSON(source)))
	return err
}
