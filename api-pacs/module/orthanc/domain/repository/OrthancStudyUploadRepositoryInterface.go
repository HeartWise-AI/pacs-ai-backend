package repository

import (
	"context"
	"time"

	"api-pacs/module/orthanc/domain/entity"
)

// OrthancStudyUploadRepositoryInterface keeps the studies users uploaded
// through the gateway's DICOMweb STOW-RS. "Live" uploads are those not deleted.
type OrthancStudyUploadRepositoryInterface interface {
	// SelectLiveUploads returns the live uploads of the studies, any tenant.
	SelectLiveUploads(ctx context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error)
	// ClaimUpload records upload as the live upload of its study. When a live
	// upload of the study already exists it is returned with created false and
	// nothing is written.
	ClaimUpload(ctx context.Context, upload entity.StudyUpload) (entity.StudyUpload, bool, error)
	// UpdateInstanceCount sets the number of instances of a live upload.
	UpdateInstanceCount(ctx context.Context, id string, count int) error
	// ListUploads returns the tenant's live uploads that stored at least one
	// instance, newest first: the user's only, or every user's when userID is
	// empty.
	ListUploads(ctx context.Context, tenantID, userID string) ([]entity.StudyUpload, error)
	// HasLiveUploadsHiddenFrom reports whether a live upload exists that the
	// user may not see: another tenant's, or another user's without viewAll.
	HasLiveUploadsHiddenFrom(ctx context.Context, tenantID, userID string, viewAll bool) (bool, error)
	// SelectExpiredUploads returns at most limit live uploads expired at now.
	SelectExpiredUploads(ctx context.Context, now time.Time, limit int) ([]entity.StudyUpload, error)
	// SelectAbandonedUploads returns at most limit live uploads that stored no
	// instance and started at or before startedBefore.
	SelectAbandonedUploads(ctx context.Context, startedBefore time.Time, limit int) ([]entity.StudyUpload, error)
	// MarkUploadDeleted sets deleted_at of a live upload.
	MarkUploadDeleted(ctx context.Context, id string, at time.Time) error
}
