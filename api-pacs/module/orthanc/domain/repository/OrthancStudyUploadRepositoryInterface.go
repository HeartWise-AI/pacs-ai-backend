package repository

import (
	"context"
	"time"

	"api-pacs/module/orthanc/domain/entity"
)

// OrthancStudyUploadRepositoryInterface keeps the studies users uploaded
// through the gateway's DICOMweb STOW-RS. An "open" upload is one not closed;
// a study has at most one, across tenants.
type OrthancStudyUploadRepositoryInterface interface {
	// SelectOpenUploads returns the open uploads of the studies, any tenant.
	SelectOpenUploads(ctx context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error)
	// SelectPrivateUploads returns the uploads that keep the studies private
	// while no tenant owns them, any tenant: every one, closed ones included,
	// but those promoted to their tenant.
	SelectPrivateUploads(ctx context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error)
	// ClaimUpload records a new upload of the study, claimed. When
	// another upload holds the study (an open one, or a closed one of another
	// user of the tenant) that one is returned with created false and nothing
	// is written; entity.ErrUploadTransitionLost when that one just let go.
	ClaimUpload(ctx context.Context, upload entity.StudyUpload) (entity.StudyUpload, bool, error)
	// TransitionUpload is the only writer of an upload's state. It applies the
	// change if the upload is in one of the expected states and returns the
	// upload after it, or entity.ErrUploadTransitionLost.
	TransitionUpload(ctx context.Context, change entity.UploadTransition) (entity.StudyUpload, error)
	// SelectUploadInstances returns the Orthanc IDs of the instances the
	// upload stored, or with refused those stored after it ended, which are
	// waiting to be deleted. Those stored are forgotten once it is closed.
	SelectUploadInstances(ctx context.Context, uploadID string, refused bool) ([]string, error)
	// RefuseInstances records instances a request stored after its upload
	// ended, but those another upload has.
	RefuseInstances(ctx context.Context, uploadID string, instanceIDs []string) error
	// LeaseRefusedDeletion reserves the deletion of an upload's refused
	// instances (StudyUpload.DeletingUntil). It returns false while another one
	// is under way, or an upload of the study is receiving instances.
	LeaseRefusedDeletion(ctx context.Context, uploadID string, at, until time.Time) (bool, error)
	// ForgetRefusedInstances ends that, once they are deleted.
	ForgetRefusedInstances(ctx context.Context, uploadID string, instanceIDs []string) error
	// SelectRefusingUploads returns at most limit uploads with refused
	// instances. Like those below, it leaves out the uploads with an ID in skip.
	SelectRefusingUploads(ctx context.Context, limit int, skip []string) ([]entity.StudyUpload, error)
	// ListUploads returns the tenant's readable uploads that stored at least
	// one instance, newest first: the user's only, or every user's when userID
	// is empty.
	ListUploads(ctx context.Context, tenantID, userID string) ([]entity.StudyUpload, error)
	// HasUploadsHiddenFrom reports whether a study no tenant owns is private
	// to someone else: an upload the user may not see, or one purging or closed.
	HasUploadsHiddenFrom(ctx context.Context, tenantID, userID string, viewAll bool) (bool, error)
	// SelectExpiredUploads returns at most limit live uploads expired at now.
	SelectExpiredUploads(ctx context.Context, now time.Time, limit int, skip []string) ([]entity.StudyUpload, error)
	// SelectAbandonedUploads returns at most limit claimed uploads (nothing
	// stored) that started at or before startedBefore.
	SelectAbandonedUploads(ctx context.Context, startedBefore time.Time, limit int, skip []string) ([]entity.StudyUpload, error)
	// SelectIdleUploads returns at most limit uploads left in receiving past
	// their LeaseUntil.
	SelectIdleUploads(ctx context.Context, now time.Time, limit int, skip []string) ([]entity.StudyUpload, error)
	// SelectPurgingUploads returns at most limit uploads left in purging past
	// their LeaseUntil.
	SelectPurgingUploads(ctx context.Context, now time.Time, limit int, skip []string) ([]entity.StudyUpload, error)
	// CountUploadsByStatus counts the uploads in each state at now.
	CountUploadsByStatus(ctx context.Context, now time.Time) ([]entity.UploadStateCount, error)
}
