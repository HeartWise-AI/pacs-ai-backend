package application

import (
	"context"
	"io"

	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// ResearchCohortServiceInterface stores research cohorts and exports their
// AI outputs as pseudonymised JSON Lines (docs/research-cohorts.md).
type ResearchCohortServiceInterface interface {
	CreateResearchCohort(ctx context.Context, data serviceTypes.CreateResearchCohort) (serviceTypes.ResearchCohort, error)
	ListResearchCohorts(ctx context.Context, actor serviceTypes.ResearchCohortActor) ([]serviceTypes.ResearchCohort, error)
	GetResearchCohort(ctx context.Context, data serviceTypes.ResearchCohortRequest) (serviceTypes.ResearchCohort, error)
	DeleteResearchCohort(ctx context.Context, data serviceTypes.ResearchCohortRequest) error
	FreezeResearchCohort(ctx context.Context, data serviceTypes.ResearchCohortRequest) (serviceTypes.ResearchCohortSnapshot, error)
	// ExportResearchCohortJSONL writes the export; start is called once,
	// before the first byte, and never when the request is refused.
	ExportResearchCohortJSONL(ctx context.Context, data serviceTypes.ExportResearchCohort, start func(truncated bool) io.Writer) (serviceTypes.PredictionsExportSummary, error)
}
