package repository

import (
	"context"
	"slices"
	"strings"

	"api-pacs/module/orthanc/domain/entity"
)

// TenantUploadsReader lists a tenant's gateway uploads of studies, open or
// closed.
type TenantUploadsReader interface {
	SelectTenantUploadsAnyState(ctx context.Context, tenantID string, studyInstanceUIDs []string) ([]entity.StudyUpload, error)
}

// TenantStudyOwners answers which studies a tenant may read from Orthanc and
// which studies any tenant owns.
type TenantStudyOwners interface {
	SelectTenantStudies(ctx context.Context, tenantID string, studyInstanceUIDs []string) ([]string, error)
	SelectOwnedStudies(ctx context.Context, studyInstanceUIDs []string) ([]string, error)
}

// UploadResultVisibility answers whether the signed-in user may read the AI
// results of a study (results are already scoped to the tenant):
//
//   - a study the tenant owns (a retrieve, ingestion) is visible to the tenant;
//   - a study the tenant only has as a gateway upload, open or closed, is
//     visible to its uploader and to holders of uploads.view_all. An upload
//     abandoned without storing anything makes nobody its uploader;
//   - any other study (no upload of this tenant) is visible to the tenant.
//
// Unlike UploadAwareTenantStudies it does not ask whether the files are still
// in Orthanc: results outlive the local copy.
type UploadResultVisibility struct {
	Owners  TenantStudyOwners
	Uploads TenantUploadsReader
}

// ResultsVisible reports whether the signed-in user of ctx may read the
// tenant's results of the study.
func (visibility *UploadResultVisibility) ResultsVisible(ctx context.Context, tenantID, studyInstanceUID string) (bool, error) {
	if visibility == nil || visibility.Uploads == nil {
		return true, nil
	}
	tenantID, studyInstanceUID = strings.TrimSpace(tenantID), strings.TrimSpace(studyInstanceUID)
	if tenantID == "" || studyInstanceUID == "" {
		return false, nil
	}
	uploads, err := visibility.Uploads.SelectTenantUploadsAnyState(ctx, tenantID, []string{studyInstanceUID})
	if err != nil {
		return false, err
	}
	uploads = slices.DeleteFunc(uploads, func(upload entity.StudyUpload) bool {
		return upload.ClosedReason == entity.UploadClosedPromoted
	})
	if len(uploads) == 0 {
		return true, nil
	}
	if visibility.Owners != nil {
		owned, err := visibility.ownedByTenant(ctx, tenantID, studyInstanceUID)
		if err != nil {
			return false, err
		}
		if owned {
			return true, nil
		}
	}
	userID, viewAll := UploadViewer(ctx)
	if userID == "" {
		return false, nil
	}
	if viewAll {
		return true, nil
	}
	for _, upload := range uploads {
		if upload.IsBy(tenantID, userID) && upload.ClosedReason != entity.UploadClosedAbandoned {
			return true, nil
		}
	}
	return false, nil
}

// ResultsVisibleSQL is ResultsVisible as an SQL condition on the study UID
// column of a list or export, for a user without uploads.view_all. The
// statement binds :tenant_id and :results_viewer, the signed-in user's ID.
// tenant_study_uploads_study_idx and the key of orthanc_tenant_studies serve it.
func ResultsVisibleSQL(studyColumn string) string {
	const uploads = `SELECT 1 FROM tenant_study_uploads upload
		WHERE upload.tenant_id = :tenant_id AND upload.closed_reason IS DISTINCT FROM 'promoted' AND upload.study_instance_uid = `
	return `(NOT EXISTS (` + uploads + studyColumn + `)
		OR EXISTS (` + uploads + studyColumn + `
			AND upload.uploaded_by_user_id = CAST(:results_viewer AS text) AND CAST(:results_viewer AS text) <> ''
			AND upload.closed_reason IS DISTINCT FROM 'abandoned')
		OR EXISTS (SELECT 1 FROM orthanc_tenant_studies owned
			WHERE owned.tenant_id = :tenant_id AND owned.study_instance_uid = ` + studyColumn + `))`
}

// ownedByTenant: owned by some tenant, and readable by this one. The default
// tenant's "unowned" rule needs no owner, so both hold only for the owner.
func (visibility *UploadResultVisibility) ownedByTenant(ctx context.Context, tenantID, studyInstanceUID string) (bool, error) {
	owned, err := visibility.Owners.SelectOwnedStudies(ctx, []string{studyInstanceUID})
	if err != nil || len(owned) == 0 {
		return false, err
	}
	readable, err := visibility.Owners.SelectTenantStudies(ctx, tenantID, []string{studyInstanceUID})
	if err != nil {
		return false, err
	}
	return len(readable) > 0, nil
}
