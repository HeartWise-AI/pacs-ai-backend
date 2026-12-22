package service

import (
	"context"
	"errors"
	"log"

	apiError "api-pacs/internal/errors"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
)

// StudyResultVisibility answers whether the signed-in user of ctx may read
// the tenant's results of a study (orthanc UploadResultVisibility).
type StudyResultVisibility interface {
	ResultsVisible(ctx context.Context, tenantID, studyInstanceUID string) (bool, error)
}

// studyResultsVisible reports whether the signed-in user of ctx may read the
// tenant's results of the study. A nil visibility disables the check.
func studyResultsVisible(ctx context.Context, visibility StudyResultVisibility, tenantID, studyInstanceUID string) (bool, error) {
	if visibility == nil {
		return true, nil
	}
	visible, err := visibility.ResultsVisible(ctx, tenantID, studyInstanceUID)
	if err != nil {
		log.Printf("[Viewer results] study visibility lookup failed tenant_id=%s err=%v", tenantID, err)
		return false, errors.New(apiError.DatabaseError)
	}
	return visible, nil
}

// requireStudyResultsVisible is studyResultsVisible for requests that name one
// study or one of its runs, reads and writes alike: a study the user may not
// read is answered as missing.
func requireStudyResultsVisible(ctx context.Context, visibility StudyResultVisibility, tenantID, studyInstanceUID string) error {
	visible, err := studyResultsVisible(ctx, visibility, tenantID, studyInstanceUID)
	if err != nil {
		return err
	}
	if !visible {
		return errors.New(apiError.MissingRecord)
	}
	return nil
}

func (service *InferenceQueryService) studyVisible(ctx context.Context, tenantID, studyInstanceUID string) (bool, error) {
	return studyResultsVisible(ctx, service.ResultVisibility, tenantID, studyInstanceUID)
}

func (service *InferenceQueryService) requireStudyVisible(ctx context.Context, tenantID, studyInstanceUID string) error {
	return requireStudyResultsVisible(ctx, service.ResultVisibility, tenantID, studyInstanceUID)
}

// requireReportReadable refuses a vote that names a stored run or execution of
// a study the user may not read. A reference that names nothing stored (a
// direct prediction, a vote on the model) is accepted.
func (service *InferenceCommandService) requireReportReadable(ctx context.Context, data types.UpdateModelFeedback) error {
	if service.ResultVisibility == nil || data.RunID == "" && data.ExecutionID == "" && data.StudyServiceJobID == "" {
		return nil
	}
	studies, err := service.InferenceProcessingRunRepositoryInterface.SelectReportStudies(
		ctx, data.TenantID, data.RunID, data.ExecutionID, data.StudyServiceJobID)
	if err != nil {
		return err
	}
	for _, studyInstanceUID := range studies {
		if err := requireStudyResultsVisible(ctx, service.ResultVisibility, data.TenantID, studyInstanceUID); err != nil {
			return err
		}
	}
	return nil
}

// privateFrom returns the user whose view of a list leaves out other users'
// private uploads, nil when they read every upload of the tenant.
func privateFrom(ctx context.Context, visibility StudyResultVisibility) *repositoryTypes.ResultsViewer {
	if visibility == nil {
		return nil
	}
	userID, viewAll := orthancRepository.UploadViewer(ctx)
	if viewAll {
		return nil
	}
	return &repositoryTypes.ResultsViewer{UserID: userID}
}
