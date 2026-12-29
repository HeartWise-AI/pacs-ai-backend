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
	// TemplateAIField is one request to the chat model for an AI field of a report.
	TemplateAIField = "ai_field"
)

// ReportTemplateEvent describes one change to a report template: which one, what
// and by whom (pseudonymised when the event is built), never its text. For an AI
// field: how it ended, from how many results and under which rules; never the request
// of the author, a result or the text.
type ReportTemplateEvent struct {
	UserID     string
	TemplateID string
	Action     string
	Version    int
	// AIField* are set for TemplateAIField only.
	AIFieldOutcome  string // written, refused, missing_inputs, unavailable
	AIFieldInputs   int
	AIFieldLanguage string
	AIFieldRules    string // version of the rules given to the model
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
	local := map[string]any{"x-template_id": templateID, "x-template_version": event.Version}
	switch event.Action {
	case TemplateCreated, TemplateUpdated, TemplateDeleted, TemplateShared, TemplateUnshared:
	case TemplateAIField:
		switch event.AIFieldOutcome {
		case "written", "refused", "missing_inputs", "unavailable":
		default:
			return invalid("AI field outcome %q", event.AIFieldOutcome)
		}
		local["x-ai_field_outcome"], local["x-ai_field_inputs"] = event.AIFieldOutcome, event.AIFieldInputs
		local["x-ai_field_language"], local["x-ai_field_rules"] = event.AIFieldLanguage, event.AIFieldRules
	default:
		return invalid("report template action %q", event.Action)
	}
	source := Source{
		Source: SourceReportTemplate, UserID: event.UserID, RunOrigin: OriginReportTemplate,
		Status: event.Action, StatusSystem: SystemReportTemplate,
		Local: local,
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
