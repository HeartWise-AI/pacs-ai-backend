package medlog

import (
	"context"
	"errors"
	"regexp"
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
	// TemplateAIPromptChanged: the AI fields of a shared template were changed.
	TemplateAIPromptChanged = "ai_prompt_changed"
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
	AIFieldOutcome   string // written, refused, missing_inputs, unavailable, limited
	AIFieldReason    string // code of a refusal or of an unavailability, "" when written
	AIFieldInputs    int    // facts sent to the model
	AIFieldUsed      int    // facts in the text
	AIFieldLanguage  string
	AIFieldRules     string // version of the rules given to the model
	AIFieldModel     string // the model that answered, "" when none was asked
	AIFieldTokensIn  int
	AIFieldTokensOut int
}

// aiFieldCode is what a rules version, a reason code and a model name look like. A
// value of another shape is not written: the audit log holds codes, never a text.
var aiFieldCode = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,79}$`)

const aiFieldMaxTokens = 10_000_000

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
	case TemplateCreated, TemplateUpdated, TemplateDeleted, TemplateShared, TemplateUnshared, TemplateAIPromptChanged:
	case TemplateAIField:
		switch event.AIFieldOutcome {
		case "written", "refused", "missing_inputs", "unavailable", "limited":
		default:
			return invalid("AI field outcome %q", event.AIFieldOutcome)
		}
		if event.AIFieldLanguage != "fr" && event.AIFieldLanguage != "en" {
			return invalid("AI field language %q", event.AIFieldLanguage)
		}
		for name, count := range map[string]int{"inputs": event.AIFieldInputs, "used": event.AIFieldUsed,
			"input tokens": event.AIFieldTokensIn, "output tokens": event.AIFieldTokensOut} {
			if count < 0 || count > aiFieldMaxTokens {
				return invalid("AI field %s %d", name, count)
			}
		}
		for name, code := range map[string]string{"rules": event.AIFieldRules, "reason": event.AIFieldReason, "model": event.AIFieldModel} {
			if code != "" && !aiFieldCode.MatchString(code) {
				return invalid("AI field %s is not a code", name)
			}
		}
		local["x-ai_field_outcome"], local["x-ai_field_reason"] = event.AIFieldOutcome, event.AIFieldReason
		local["x-ai_field_inputs"], local["x-ai_field_used"] = event.AIFieldInputs, event.AIFieldUsed
		local["x-ai_field_language"], local["x-ai_field_rules"] = event.AIFieldLanguage, event.AIFieldRules
		local["x-ai_field_model"] = event.AIFieldModel
		local["x-ai_field_tokens_in"], local["x-ai_field_tokens_out"] = event.AIFieldTokensIn, event.AIFieldTokensOut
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
