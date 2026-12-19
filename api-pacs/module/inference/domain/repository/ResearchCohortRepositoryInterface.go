package repository

import (
	"context"

	"api-pacs/module/inference/infrastructure/repository/types"
)

// ResearchCohortRepositoryInterface stores research cohorts and their frozen
// memberships. Every method is scoped to one tenant; a cohort of another
// tenant is reported missing.
type ResearchCohortRepositoryInterface interface {
	// CreateResearchCohort, DeleteResearchCohort and CreateResearchCohortSnapshot
	// run audit in the same transaction as the change (fail closed).
	CreateResearchCohort(ctx context.Context, data types.CreateResearchCohort, audit types.ResearchCohortAudit) (types.ResearchCohortRow, error)
	// ListResearchCohorts returns the tenant's cohorts, newest first, without study lists.
	ListResearchCohorts(ctx context.Context, tenantID string) ([]types.ResearchCohortRow, error)
	// GetResearchCohort returns one cohort with its stored study list.
	GetResearchCohort(ctx context.Context, tenantID, cohortID string) (types.ResearchCohortRow, error)
	// DeleteResearchCohort deletes a cohort and its snapshots.
	DeleteResearchCohort(ctx context.Context, tenantID, cohortID string, audit types.ResearchCohortAudit) error
	// CreateResearchCohortSnapshot stores the next version of a cohort's frozen membership.
	CreateResearchCohortSnapshot(ctx context.Context, data types.CreateResearchCohortSnapshot, audit types.ResearchCohortAudit) (types.ResearchCohortSnapshotRow, error)
	// ListResearchCohortSnapshots returns the versions of a cohort, newest first, without study lists.
	ListResearchCohortSnapshots(ctx context.Context, tenantID, cohortID string) ([]types.ResearchCohortSnapshotRow, error)
	// GetResearchCohortSnapshot returns one version with its study list; version 0 is the latest.
	GetResearchCohortSnapshot(ctx context.Context, tenantID, cohortID string, version int) (types.ResearchCohortSnapshotRow, error)
}
