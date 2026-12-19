package types

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"
)

// Research cohort kinds.
const (
	// ResearchCohortKindFilters selects exams with the filters of the AI
	// Predictions JSON Lines export.
	ResearchCohortKindFilters = "filters"
	// ResearchCohortKindStudies is an explicit list of Study Instance UIDs.
	ResearchCohortKindStudies = "studies"
)

// ResearchCohortRow is one research cohort. FiltersJSON and StudiesJSON are
// the stored JSON (filter object, UID array); StudyCount, Snapshots and
// LatestVersion are computed by the queries.
type ResearchCohortRow struct {
	ID            string     `db:"id"`
	TenantID      string     `db:"tenant_id"`
	Name          string     `db:"name"`
	Description   string     `db:"description"`
	Kind          string     `db:"kind"`
	FiltersJSON   []byte     `db:"filters"`
	StudiesJSON   []byte     `db:"study_instance_uids"`
	StudyCount    int        `db:"study_count"`
	CreatedBy     string     `db:"created_by"`
	CreatedAt     time.Time  `db:"created_at"`
	Snapshots     int        `db:"snapshots"`
	LatestVersion int        `db:"latest_version"`
	LatestFrozen  *time.Time `db:"latest_frozen_at"`
}

// CreateResearchCohort is the row to insert. FiltersJSON and StudiesJSON
// must be valid JSON.
type CreateResearchCohort struct {
	TenantID    string
	Name        string
	Description string
	Kind        string
	FiltersJSON string
	StudiesJSON string
	CreatedBy   string
}

// ResearchCohortSnapshotRow is one frozen membership of a cohort. StudiesJSON
// is read by GetResearchCohortSnapshot only.
type ResearchCohortSnapshotRow struct {
	CohortID    string    `db:"cohort_id"`
	Version     int       `db:"version"`
	StudyCount  int       `db:"study_count"`
	Truncated   bool      `db:"truncated"`
	FrozenBy    string    `db:"frozen_by"`
	FrozenAt    time.Time `db:"frozen_at"`
	StudiesJSON []byte    `db:"study_instance_uids"`
}

// CreateResearchCohortSnapshot freezes the resolved exams of a cohort as the
// next version.
type CreateResearchCohortSnapshot struct {
	TenantID    string
	CohortID    string
	StudiesJSON string
	StudyCount  int
	Truncated   bool
	FrozenBy    string
	FrozenAt    time.Time
}

// ResearchCohortAudit writes the MedLog event of a cohort change with exec,
// inside the change's transaction: when it fails, the change is rolled back
// and its error returned. version is the frozen version (freeze only).
type ResearchCohortAudit func(ctx context.Context, exec sqlx.ExecerContext, cohortID string, version int) error
