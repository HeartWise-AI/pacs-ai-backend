package medlog

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// SourceResearchCohort is a change to a research cohort (created, frozen,
// deleted). Cohort exports are logged as data exports with x-cohort_id.
const SourceResearchCohort = "research-cohort"

// OriginResearchCohort is the trigger code of a cohort event. It is not a
// model run.
const OriginResearchCohort = "research-cohort"

// SystemResearchCohort codes the action of a cohort event.
const SystemResearchCohort = "https://pacs-ai.co/medlog/research-cohort"

// RunPrefixResearchCohort starts the run_id of a cohort's events: every event
// of one cohort shares run_id cohort-<cohort id>.
const RunPrefixResearchCohort = "cohort-"

// Cohort actions.
const (
	CohortCreated = "created"
	CohortFrozen  = "frozen"
	CohortDeleted = "deleted"
)

// CohortEvent describes one change to a research cohort. It holds no patient
// identifier: the cohort is named by its ID, its studies are only counted
// and the filters are coded values. The user is pseudonymised when the
// event is built.
type CohortEvent struct {
	UserID   string
	CohortID string
	// Kind is filters or studies.
	Kind string
	// Action is CohortCreated, CohortFrozen or CohortDeleted.
	Action string
	// Version is the frozen version (CohortFrozen only).
	Version int
	// StudyCount is the number of studies listed (studies) or frozen.
	StudyCount int
	Truncated  bool
	// Filters are the filters of a filters cohort, as x-filter_<name>.
	Filters map[string]string
}

func (event CohortEvent) source() Source {
	local := map[string]any{
		"x-cohort_id":   event.CohortID,
		"x-cohort_kind": event.Kind,
		"x-study_count": event.StudyCount,
	}
	if event.Action == CohortFrozen {
		local["x-cohort_version"] = event.Version
		local["x-truncated"] = event.Truncated
	}
	for name, value := range event.Filters {
		if value = strings.TrimSpace(value); value != "" {
			local["x-filter_"+name] = value
		}
	}
	return Source{
		Source: SourceResearchCohort, UserID: event.UserID, RunOrigin: OriginResearchCohort,
		Status: event.Action, StatusSystem: SystemResearchCohort, Local: local,
	}
}

// LogCohort logs a change to a research cohort as an internal-artifact event
// under run_id cohort-<cohort id>.
func (r *Recorder) LogCohort(ctx context.Context, tenantID string, event CohortEvent, at time.Time) error {
	if r == nil || r.DB == nil {
		return errors.New("medlog: no database")
	}
	return r.LogCohortIn(ctx, r.DB, tenantID, event, at)
}

// LogCohortIn writes the event with exec, e.g. inside the transaction of the
// cohort change, so the change and its event are kept or rolled back together.
func (r *Recorder) LogCohortIn(ctx context.Context, exec sqlx.ExecerContext, tenantID string, event CohortEvent, at time.Time) error {
	if exec == nil {
		return errors.New("medlog: no database")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return invalid("tenant_id is required")
	}
	if strings.TrimSpace(event.CohortID) == "" {
		return invalid("cohort_id is required")
	}
	switch event.Action {
	case CohortCreated, CohortFrozen, CohortDeleted:
	default:
		return invalid("cohort action %q", event.Action)
	}
	source := event.source()
	runID := RunPrefixResearchCohort + strings.TrimSpace(event.CohortID)
	if err := checkExport(tenantID, runID, nil, source, at); err != nil {
		return err
	}
	_, err := exec.ExecContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, event_time, source)
		VALUES ($1, 'internal-artifact', $2, $3, $4::jsonb)`,
		tenantID, runID, at, string(encodeJSON(source)))
	return err
}
