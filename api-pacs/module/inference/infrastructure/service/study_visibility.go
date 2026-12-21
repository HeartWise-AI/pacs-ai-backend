package service

import (
	"context"
	"errors"
	"log"

	apiError "api-pacs/internal/errors"
)

// studyVisible reports whether the signed-in user of ctx may read the study
// of the tenant. It applies the same rules as predict (tenantRetrievedStudy):
// a private gateway upload is visible to its uploader and to holders of
// uploads.view_all only. Nil TenantStudies disables the check.
func (service *InferenceQueryService) studyVisible(ctx context.Context, tenantID, studyInstanceUID string) (bool, error) {
	if service.TenantStudies == nil {
		return true, nil
	}
	studies, err := service.TenantStudies.SelectTenantStudies(ctx, tenantID, []string{studyInstanceUID})
	if err != nil {
		log.Printf("[Viewer results] study visibility lookup failed tenant_id=%s err=%v", tenantID, err)
		return false, errors.New(apiError.DatabaseError)
	}
	return len(studies) > 0, nil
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
