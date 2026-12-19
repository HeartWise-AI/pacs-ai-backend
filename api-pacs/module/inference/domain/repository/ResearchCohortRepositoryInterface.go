package repository

import (
	"context"

	"api-pacs/module/inference/infrastructure/repository/types"
)

// ResearchCohortRepositoryInterface stores research cohorts and their frozen
// memberships. Every method is scoped to one tenant; a cohort of another
// tenant is reported missing.
type ResearchCohortRepositoryInterface interface {
	CreateResearchCohort(ctx context.Context, data types.CreateResearchCohort) (types.ResearchCohortRow, error)
	// ListResearchCohorts returns the tenant's cohorts, newest first, without study lists.
	ListResearchCohorts(ctx context.Context, tenantID string) ([]types.ResearchCohortRow, error)
	// GetResearchCohort returns one cohort with its stored study list.
	GetResearchCohort(ctx context.Context, tenantID, cohortID string) (types.ResearchCohortRow, error)
	// DeleteResearchCohort deletes a cohort and its snapshots.
	DeleteResearchCohort(ctx context.Context, tenantID, cohortID string) error
	// CreateResearchCohortSnapshot stores the next version of a cohort's frozen membership.
	CreateResearchCohortSnapshot(ctx context.Context, data types.CreateResearchCohortSnapshot) (types.ResearchCohortSnapshotRow, error)
	// ListResearchCohortSnapshots returns the versions of a cohort, newest first, without study lists.
	ListResearchCohortSnapshots(ctx context.Context, tenantID, cohortID string) ([]types.ResearchCohortSnapshotRow, error)
	// GetResearchCohortSnapshot returns one version with its study list; version 0 is the latest.
	GetResearchCohortSnapshot(ctx context.Context, tenantID, cohortID string, version int) (types.ResearchCohortSnapshotRow, error)
}
