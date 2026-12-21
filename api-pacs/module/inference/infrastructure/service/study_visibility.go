package service

import (
	"context"
	"errors"
	"log"

	apiError "api-pacs/internal/errors"
)

// StudyResultVisibility answers whether the signed-in user of ctx may read
// the tenant's results of a study (orthanc UploadResultVisibility).
type StudyResultVisibility interface {
	ResultsVisible(ctx context.Context, tenantID, studyInstanceUID string) (bool, error)
}

// studyVisible reports whether the signed-in user of ctx may read the
// tenant's results of the study. Nil ResultVisibility disables the check.
func (service *InferenceQueryService) studyVisible(ctx context.Context, tenantID, studyInstanceUID string) (bool, error) {
	if service.ResultVisibility == nil {
		return true, nil
	}
	visible, err := service.ResultVisibility.ResultsVisible(ctx, tenantID, studyInstanceUID)
	if err != nil {
		log.Printf("[Viewer results] study visibility lookup failed tenant_id=%s err=%v", tenantID, err)
		return false, errors.New(apiError.DatabaseError)
	}
	return visible, nil
}

// requireStudyVisible is studyVisible for routes that name one study: a study
// the user may not read is answered as missing.
func (service *InferenceQueryService) requireStudyVisible(ctx context.Context, tenantID, studyInstanceUID string) error {
	visible, err := service.studyVisible(ctx, tenantID, studyInstanceUID)
	if err != nil {
		return err
	}
	if !visible {
		return errors.New(apiError.MissingRecord)
	}
	return nil
}
