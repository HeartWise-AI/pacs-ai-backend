package repository

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"

	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// OrthancStudyUploadRepository keeps the studies users uploaded through the
// gateway in tenant_study_uploads (migration 000018).
type OrthancStudyUploadRepository struct {
	PostgresSQLDBHandlerInterface postgresqlTypes.PostgresSQLDBHandlerInterface
}

const studyUploadColumns = `id, tenant_id, study_instance_uid, uploaded_by_user_id, uploaded_by_name,
    uploaded_at, expires_at, instance_count, deleted_at`

const selectLiveUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE deleted_at IS NULL AND study_instance_uid = ANY(CAST(:study_instance_uids AS text[]))`

// A closed (deleted) row of the same tenant and study is reused; a live one
// is left alone and nothing is returned. A live upload of another tenant
// violates tenant_study_uploads_live_study_idx.
const claimUploadSQL = `
INSERT INTO tenant_study_uploads (tenant_id, study_instance_uid, uploaded_by_user_id, uploaded_by_name, uploaded_at, expires_at, instance_count)
VALUES (:tenant_id, :study_instance_uid, :uploaded_by_user_id, :uploaded_by_name, :uploaded_at, :expires_at, 0)
ON CONFLICT (tenant_id, study_instance_uid) DO UPDATE SET
    uploaded_by_user_id = EXCLUDED.uploaded_by_user_id,
    uploaded_by_name = EXCLUDED.uploaded_by_name,
    uploaded_at = EXCLUDED.uploaded_at,
    expires_at = EXCLUDED.expires_at,
    instance_count = 0,
    deleted_at = NULL
WHERE tenant_study_uploads.deleted_at IS NOT NULL
  AND tenant_study_uploads.uploaded_by_user_id = EXCLUDED.uploaded_by_user_id
RETURNING ` + studyUploadColumns

const updateUploadInstanceCountSQL = `
UPDATE tenant_study_uploads SET instance_count = :instance_count
WHERE id = CAST(:id AS uuid) AND deleted_at IS NULL`

const listUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE tenant_id = :tenant_id AND deleted_at IS NULL AND instance_count > 0
  AND (CAST(:user_id AS text) = '' OR uploaded_by_user_id = :user_id)
ORDER BY uploaded_at DESC, id`

const hiddenUploadsSQL = `
SELECT EXISTS (
    SELECT 1 FROM tenant_study_uploads
    WHERE deleted_at IS NULL
      AND NOT (tenant_id = :tenant_id AND (CAST(:view_all AS boolean) OR uploaded_by_user_id = :user_id))
)`

const selectExpiredUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE deleted_at IS NULL AND expires_at <= :now
ORDER BY expires_at, id
LIMIT :limit`

const selectAbandonedUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE deleted_at IS NULL AND instance_count = 0 AND uploaded_at <= :started_before
ORDER BY uploaded_at, id
LIMIT :limit`

const markUploadDeletedSQL = `
UPDATE tenant_study_uploads SET deleted_at = :deleted_at
WHERE id = CAST(:id AS uuid) AND deleted_at IS NULL`

// dropTenantUploadSQL removes the live upload of a study the tenant now owns
// through a retrieve: normal tenant rules apply from then on.
const dropTenantUploadSQL = `
DELETE FROM tenant_study_uploads
WHERE tenant_id = :tenant_id AND study_instance_uid = :study_instance_uid AND deleted_at IS NULL`

const selectTenantUploadsAnyStateSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE tenant_id = :tenant_id AND study_instance_uid = ANY(CAST(:study_instance_uids AS text[]))`

// SelectTenantUploadsAnyState returns the tenant's uploads of the studies,
// live or deleted (an expired upload keeps its rows, and its results stay
// private).
func (repository *OrthancStudyUploadRepository) SelectTenantUploadsAnyState(ctx context.Context, tenantID string, studyInstanceUIDs []string) ([]entity.StudyUpload, error) {
	uploads := []entity.StudyUpload{}
	if tenantID == "" || len(studyInstanceUIDs) == 0 {
		return uploads, nil
	}
	if err := repository.PostgresSQLDBHandlerInterface.Query(selectTenantUploadsAnyStateSQL, map[string]interface{}{
		"tenant_id":           tenantID,
		"study_instance_uids": pq.Array(studyInstanceUIDs),
	}, &uploads); err != nil {
		log.Println(err)
		return nil, err
	}
	return uploads, nil
}

// SelectLiveUploads returns the live uploads of the studies, any tenant.
func (repository *OrthancStudyUploadRepository) SelectLiveUploads(ctx context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error) {
	uploads := []entity.StudyUpload{}
	if len(studyInstanceUIDs) == 0 {
		return uploads, nil
	}
	if err := repository.PostgresSQLDBHandlerInterface.Query(selectLiveUploadsSQL, map[string]interface{}{
		"study_instance_uids": pq.Array(studyInstanceUIDs),
	}, &uploads); err != nil {
		log.Println(err)
		return nil, err
	}
	return uploads, nil
}

// IsLiveTenantUpload reports whether the study is a live upload of the tenant.
// The AI usage log uses it to check a viewer's upload-autorun claim.
func (repository *OrthancStudyUploadRepository) IsLiveTenantUpload(ctx context.Context, tenantID, studyInstanceUID string) (bool, error) {
	if tenantID == "" || studyInstanceUID == "" {
		return false, nil
	}
	uploads, err := repository.SelectLiveUploads(ctx, []string{studyInstanceUID})
	if err != nil {
		return false, err
	}
	for _, upload := range uploads {
		if upload.TenantID == tenantID {
			return true, nil
		}
	}
	return false, nil
}

// ClaimUpload records upload as the live upload of its study, or returns the
// live upload already recorded.
func (repository *OrthancStudyUploadRepository) ClaimUpload(ctx context.Context, upload entity.StudyUpload) (entity.StudyUpload, bool, error) {
	var created entity.StudyUpload
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(claimUploadSQL, map[string]interface{}{
		"tenant_id":           upload.TenantID,
		"study_instance_uid":  upload.StudyInstanceUID,
		"uploaded_by_user_id": upload.UploadedByUserID,
		"uploaded_by_name":    upload.UploadedByName,
		"uploaded_at":         upload.UploadedAt,
		"expires_at":          upload.ExpiresAt,
	}, &created)
	if err == nil {
		return created, true, nil
	}
	var pgErr *pgconn.PgError
	if !errors.Is(err, sql.ErrNoRows) && !(errors.As(err, &pgErr) && pgErr.Code == "23505") {
		log.Println(err)
		return entity.StudyUpload{}, false, err
	}
	live, err := repository.SelectLiveUploads(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return entity.StudyUpload{}, false, err
	}
	if len(live) > 0 {
		return live[0], false, nil
	}
	// A closed upload of another user of the tenant: its results stay theirs
	// (UploadResultVisibility), so the study cannot be uploaded again by someone else.
	closed, err := repository.SelectTenantUploadsAnyState(ctx, upload.TenantID, []string{upload.StudyInstanceUID})
	if err != nil {
		return entity.StudyUpload{}, false, err
	}
	if len(closed) > 0 {
		return closed[0], false, nil
	}
	return entity.StudyUpload{}, false, errors.New("upload claim conflicted without a live upload")
}

// UpdateInstanceCount sets the number of instances of a live upload.
func (repository *OrthancStudyUploadRepository) UpdateInstanceCount(ctx context.Context, id string, count int) error {
	_, err := repository.PostgresSQLDBHandlerInterface.Execute(updateUploadInstanceCountSQL, map[string]interface{}{
		"id": id, "instance_count": count,
	})
	if err != nil {
		log.Println(err)
	}
	return err
}

// ListUploads returns the tenant's live uploads, the user's only unless
// userID is empty.
func (repository *OrthancStudyUploadRepository) ListUploads(ctx context.Context, tenantID, userID string) ([]entity.StudyUpload, error) {
	uploads := []entity.StudyUpload{}
	if tenantID == "" {
		return uploads, nil
	}
	if err := repository.PostgresSQLDBHandlerInterface.Query(listUploadsSQL, map[string]interface{}{
		"tenant_id": tenantID, "user_id": userID,
	}, &uploads); err != nil {
		log.Println(err)
		return nil, err
	}
	return uploads, nil
}

// HasLiveUploadsHiddenFrom reports whether a live upload exists that the user
// may not see.
func (repository *OrthancStudyUploadRepository) HasLiveUploadsHiddenFrom(ctx context.Context, tenantID, userID string, viewAll bool) (bool, error) {
	var hidden []bool
	if err := repository.PostgresSQLDBHandlerInterface.Query(hiddenUploadsSQL, map[string]interface{}{
		"tenant_id": tenantID, "user_id": userID, "view_all": viewAll,
	}, &hidden); err != nil {
		log.Println(err)
		return true, err
	}
	return len(hidden) != 1 || hidden[0], nil
}

// SelectExpiredUploads returns at most limit live uploads expired at now.
func (repository *OrthancStudyUploadRepository) SelectExpiredUploads(ctx context.Context, now time.Time, limit int) ([]entity.StudyUpload, error) {
	uploads := []entity.StudyUpload{}
	if err := repository.PostgresSQLDBHandlerInterface.Query(selectExpiredUploadsSQL, map[string]interface{}{
		"now": now, "limit": limit,
	}, &uploads); err != nil {
		log.Println(err)
		return nil, err
	}
	return uploads, nil
}

// SelectAbandonedUploads returns live uploads that stored nothing and started
// at or before startedBefore.
func (repository *OrthancStudyUploadRepository) SelectAbandonedUploads(ctx context.Context, startedBefore time.Time, limit int) ([]entity.StudyUpload, error) {
	uploads := []entity.StudyUpload{}
	if err := repository.PostgresSQLDBHandlerInterface.Query(selectAbandonedUploadsSQL, map[string]interface{}{
		"started_before": startedBefore, "limit": limit,
	}, &uploads); err != nil {
		log.Println(err)
		return nil, err
	}
	return uploads, nil
}

// MarkUploadDeleted sets deleted_at of a live upload.
func (repository *OrthancStudyUploadRepository) MarkUploadDeleted(ctx context.Context, id string, at time.Time) error {
	_, err := repository.PostgresSQLDBHandlerInterface.Execute(markUploadDeletedSQL, map[string]interface{}{
		"id": id, "deleted_at": at,
	})
	if err != nil {
		log.Println(err)
	}
	return err
}

var _ repository.OrthancStudyUploadRepositoryInterface = (*OrthancStudyUploadRepository)(nil)
