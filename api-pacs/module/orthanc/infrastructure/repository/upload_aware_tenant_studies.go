package repository

import (
	"context"
	"log"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// UploadAwareTenantStudies answers which studies a signed-in user may read,
// adding the studies uploaded through the gateway to the tenant rules:
//
//   - an upload of a study that no tenant owns is visible to its uploader,
//     and to users of the same tenant holding uploads.view_all, while it is
//     readable (entity.StudyUpload.Readable); nobody else reads it, the
//     install's default tenant included;
//   - a study no tenant owns whose upload is purging or closed is nobody's,
//     whatever Orthanc still holds of it;
//   - once a tenant owns the study (a retrieve, ingestion records of another
//     tenant), the upload grants nothing and tenant rules apply;
//   - when Intact is set, an upload whose study holds instances the upload
//     did not store (a study with the same UID received later) grants
//     nothing either, so a placeholder upload cannot reveal them.
//
// The user and their access are read from the request context (the
// token-session guards); without a user, uploads are visible to nobody.
type UploadAwareTenantStudies struct {
	Owners  repository.OrthancTenantStudyOwnershipInterface
	Uploads repository.OrthancStudyUploadRepositoryInterface
	// Intact reports whether the study holds only what the upload stored.
	Intact func(ctx context.Context, upload entity.StudyUpload) (bool, error)
}

// UploadViewer returns the signed-in user of ctx and whether they see every
// upload of their tenant.
func UploadViewer(ctx context.Context) (string, bool) {
	userID, _ := ctx.Value(iamTypes.UserIDCtx).(string)
	if userID == "" {
		return "", false
	}
	return userID, accessctx.Has(ctx, accessEntity.PermUploadsViewAll)
}

// UploadVisibleTo reports whether the upload is visible to the user of the
// tenant, the study being owned by no tenant.
func UploadVisibleTo(upload entity.StudyUpload, tenantID, userID string, viewAll bool) bool {
	if upload.TenantID != tenantID || userID == "" {
		return false
	}
	return viewAll || upload.UploadedByUserID == userID
}

// InsertTenantStudy records that the study belongs to the tenant.
func (studies *UploadAwareTenantStudies) InsertTenantStudy(ctx context.Context, tenantID, studyInstanceUID string) error {
	return studies.Owners.InsertTenantStudy(ctx, tenantID, studyInstanceUID)
}

// SelectTenantStudies returns the studies among studyInstanceUIDs that the
// signed-in user of the tenant may read.
func (studies *UploadAwareTenantStudies) SelectTenantStudies(ctx context.Context, tenantID string, studyInstanceUIDs []string) ([]string, error) {
	base, err := studies.Owners.SelectTenantStudies(ctx, tenantID, studyInstanceUIDs)
	if err != nil || studies.Uploads == nil || len(studyInstanceUIDs) == 0 {
		return base, err
	}
	uploads, err := studies.Uploads.SelectPrivateUploads(ctx, studyInstanceUIDs)
	if err != nil {
		return nil, err
	}
	if len(uploads) == 0 {
		return base, nil
	}
	uploaded := map[string][]entity.StudyUpload{}
	var uploadedUIDs []string
	for _, upload := range uploads {
		if _, seen := uploaded[upload.StudyInstanceUID]; !seen {
			uploadedUIDs = append(uploadedUIDs, upload.StudyInstanceUID)
		}
		uploaded[upload.StudyInstanceUID] = append(uploaded[upload.StudyInstanceUID], upload)
	}
	owned, err := studies.Owners.SelectOwnedStudies(ctx, uploadedUIDs)
	if err != nil {
		return nil, err
	}
	ownedSet := map[string]struct{}{}
	for _, uid := range owned {
		ownedSet[uid] = struct{}{}
	}
	userID, viewAll := UploadViewer(ctx)
	visibleUpload := func(uid string) bool {
		for _, upload := range uploaded[uid] {
			if !upload.Readable() || !UploadVisibleTo(upload, tenantID, userID, viewAll) {
				continue
			}
			if studies.Intact == nil {
				return true
			}
			intact, err := studies.Intact(ctx, upload)
			if err != nil {
				log.Printf("[study-uploads] cannot check upload %s, hiding it: %v", upload.ID, err)
				return false
			}
			if !intact {
				log.Printf("[study-uploads] upload %s holds instances it did not store, hiding it", upload.ID)
			}
			return intact
		}
		return false
	}

	visible := make([]string, 0, len(base))
	included := map[string]struct{}{}
	for _, uid := range base {
		_, isOwned := ownedSet[uid]
		if _, isUploaded := uploaded[uid]; isUploaded && !isOwned && !visibleUpload(uid) {
			continue // only the default tenant's "unowned" rule matched
		}
		visible = append(visible, uid)
		included[uid] = struct{}{}
	}
	for _, uid := range uploadedUIDs {
		if _, done := included[uid]; done {
			continue
		}
		if _, isOwned := ownedSet[uid]; !isOwned && visibleUpload(uid) {
			visible = append(visible, uid)
			included[uid] = struct{}{}
		}
	}
	return visible, nil
}

// SelectOwnedStudies returns the studies among studyInstanceUIDs that a tenant owns.
func (studies *UploadAwareTenantStudies) SelectOwnedStudies(ctx context.Context, studyInstanceUIDs []string) ([]string, error) {
	return studies.Owners.SelectOwnedStudies(ctx, studyInstanceUIDs)
}

// SeesEveryStudy reports whether the signed-in user may read every study of
// the shared Orthanc: the tenant sees every study and no upload
// keeps a study from the user.
func (studies *UploadAwareTenantStudies) SeesEveryStudy(ctx context.Context, tenantID string) (bool, error) {
	every, err := studies.Owners.SeesEveryStudy(ctx, tenantID)
	if err != nil || !every || studies.Uploads == nil {
		return every, err
	}
	userID, viewAll := UploadViewer(ctx)
	hidden, err := studies.Uploads.HasUploadsHiddenFrom(ctx, tenantID, userID, viewAll)
	if err != nil {
		return false, err
	}
	return !hidden, nil
}

// SelectTenantStudyEvidence returns the tenants the ingestion records tie to each study.
func (studies *UploadAwareTenantStudies) SelectTenantStudyEvidence(ctx context.Context, studyInstanceUIDs []string) (map[string][]string, error) {
	return studies.Owners.SelectTenantStudyEvidence(ctx, studyInstanceUIDs)
}

var _ repository.OrthancTenantStudyOwnershipInterface = (*UploadAwareTenantStudies)(nil)
