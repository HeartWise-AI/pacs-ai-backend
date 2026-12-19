package types

import "time"

// ResearchCohortActor is the authenticated caller of a research cohort
// request. The tenant, user and role come from the session only.
type ResearchCohortActor struct {
	TenantID string
	UserID   string
	Role     string
	// CanUseCohorts is true when the session holds research.cohorts.
	CanUseCohorts bool
	// AllowModelName, when set, must accept a line's model name for the
	// export to write it (models withheld from the session's access).
	AllowModelName func(modelName string) bool
}

// ResearchCohortFilters are the stored filters of a filters cohort: the
// filters of the AI Predictions JSON Lines export without the free-text
// search and the launcher (they may hold identifiers). View is all
// (default) or automatic; a cohort is shared, so "mine" is refused.
type ResearchCohortFilters struct {
	View     string     `json:"view,omitempty"`
	Model    string     `json:"model,omitempty"`
	Status   string     `json:"status,omitempty"`
	Modality string     `json:"modality,omitempty"`
	From     *time.Time `json:"from,omitempty"`
	To       *time.Time `json:"to,omitempty"`
}

// CreateResearchCohort defines a cohort: exactly one of Filters and
// StudyInstanceUIDs.
type CreateResearchCohort struct {
	Actor             ResearchCohortActor
	Name              string
	Description       string
	Filters           *ResearchCohortFilters
	StudyInstanceUIDs []string
}

// ResearchCohortRequest names one cohort of the caller's tenant.
type ResearchCohortRequest struct {
	Actor    ResearchCohortActor
	CohortID string
}

// ExportResearchCohort exports a cohort. Version is "" (the latest frozen
// version, else the live definition), "live", or a frozen version number.
type ExportResearchCohort struct {
	Actor    ResearchCohortActor
	CohortID string
	Version  string
	Options  PredictionsJSONLOptions
}

// ResearchCohortSnapshot is one frozen membership, without its studies.
type ResearchCohortSnapshot struct {
	Version    int       `json:"version"`
	StudyCount int       `json:"studyCount"`
	Truncated  bool      `json:"truncated"`
	FrozenBy   string    `json:"frozenBy"`
	FrozenAt   time.Time `json:"frozenAt"`
}

// ResearchCohort is a cohort as the API returns it. Study Instance UIDs are
// never returned: an explicit list is only counted.
type ResearchCohort struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Kind        string                 `json:"kind"`
	Filters     *ResearchCohortFilters `json:"filters,omitempty"`
	// StudyCount is the number of listed studies (kind studies).
	StudyCount     int        `json:"studyCount"`
	CreatedBy      string     `json:"createdBy"`
	CreatedAt      time.Time  `json:"createdAt"`
	LatestVersion  int        `json:"latestVersion"`
	LatestFrozenAt *time.Time `json:"latestFrozenAt"`
	// Snapshots is filled by the single-cohort read only.
	Snapshots []ResearchCohortSnapshot `json:"snapshots,omitempty"`
}
