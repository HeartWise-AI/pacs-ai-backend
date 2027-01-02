package application

import (
	"context"

	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// RunLabelProviderInterface reads and changes the labels study-service keeps
// on model runs (one study-service job each) and the tenant's label catalog.
type RunLabelProviderInterface interface {
	// GetJobLabels returns found=false when the job is not the tenant's.
	GetJobLabels(ctx context.Context, tenantID, jobID string) (serviceTypes.StudyServiceJobLabels, bool, error)
	// AddJobLabel returns added=false when the run already had the label.
	// audit is forwarded so study-service can log the change in MedLog.
	AddJobLabel(ctx context.Context, tenantID, jobID, label, createdBy string, audit serviceTypes.RunLabelAudit) (labels serviceTypes.StudyServiceJobLabels, added bool, err error)
	RemoveJobLabel(ctx context.Context, tenantID, jobID, label, removedBy string, audit serviceTypes.RunLabelAudit) (serviceTypes.StudyServiceJobLabels, error)
	// ReplaceJobLabel removes label and adds replaceWith in one step.
	ReplaceJobLabel(ctx context.Context, tenantID, jobID, label, replaceWith, changedBy string, audit serviceTypes.RunLabelAudit) (serviceTypes.StudyServiceJobLabels, error)
	// ChooseBestRun makes the run the best result of its exam, model and
	// phase; UndoBestRun gives the result back to the automatic rule.
	ChooseBestRun(ctx context.Context, tenantID, jobID, chosenBy string, audit serviceTypes.RunLabelAudit) (serviceTypes.StudyServiceBestRun, error)
	UndoBestRun(ctx context.Context, tenantID, jobID, removedBy string, audit serviceTypes.RunLabelAudit) (serviceTypes.StudyServiceBestRun, error)
	GetRunLabelCatalog(ctx context.Context, tenantID string) (serviceTypes.RunLabelCatalog, error)
}
