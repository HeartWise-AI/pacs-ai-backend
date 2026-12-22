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
// gateway in tenant_study_uploads (migrations 000018 and 000026).
type OrthancStudyUploadRepository struct {
	PostgresSQLDBHandlerInterface postgresqlTypes.PostgresSQLDBHandlerInterface
}

const studyUploadColumns = `id, tenant_id, study_instance_uid, uploaded_by_user_id, uploaded_by_name,
    uploaded_at, expires_at, instance_count, deleted_at, status, COALESCE(closed_reason, '') AS closed_reason,
    status_changed_at, open_requests, accepted_requests, lease_until, uncertain_until, deleting_until`

const selectOpenUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE status <> 'closed' AND study_instance_uid = ANY(CAST(:study_instance_uids AS text[]))
ORDER BY uploaded_at DESC, id`

const selectPrivateUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE closed_reason IS DISTINCT FROM 'promoted' AND study_instance_uid = ANY(CAST(:study_instance_uids AS text[]))
ORDER BY uploaded_at DESC, id`

// A closed upload of another user of the tenant that stored something holds
// the study: its AI results stay that user's (UploadResultVisibility). An open
// upload of any tenant violates tenant_study_uploads_live_study_idx.
const claimUploadSQL = `
INSERT INTO tenant_study_uploads (tenant_id, study_instance_uid, uploaded_by_user_id, uploaded_by_name, uploaded_at, expires_at,
    status, status_changed_at, instance_count)
SELECT CAST(:tenant_id AS text), CAST(:study_instance_uid AS text), CAST(:uploaded_by_user_id AS text), CAST(:uploaded_by_name AS text),
    CAST(:uploaded_at AS timestamptz), CAST(:expires_at AS timestamptz),
    'claimed', CAST(:uploaded_at AS timestamptz), 0
WHERE NOT EXISTS (
    SELECT 1 FROM tenant_study_uploads held
    WHERE held.study_instance_uid = :study_instance_uid AND held.tenant_id = :tenant_id
      AND held.uploaded_by_user_id <> :uploaded_by_user_id
      AND held.status = 'closed' AND held.closed_reason NOT IN ('abandoned', 'promoted')
)
RETURNING ` + studyUploadColumns

// transitionUploadSQL is the only statement that changes an upload. It writes
// nothing (no row returned) when the upload left the expected states, expired
// before a request was accepted, or is still held by a lease. It records the
// instances in the same statement, and forgets them once the upload is
// closed. One just stored was not in Orthanc before, so a refusal of it by an
// earlier upload is over; one found there stays the upload's that has it. The count never returns to zero, so claimed and abandoned are out of
// reach of an upload that ever stored something. A concurrent request's
// instances may miss in it until the last one settles the upload.
const transitionUploadSQL = `
WITH changed AS (
UPDATE tenant_study_uploads SET
    status = :to_status,
    closed_reason = NULLIF(CAST(:closed_reason AS text), ''),
    deleted_at = CASE WHEN CAST(:to_status AS text) = 'closed' THEN CAST(:at AS timestamptz) END,
    status_changed_at = CASE WHEN status = :to_status THEN status_changed_at ELSE CAST(:at AS timestamptz) END,
    instance_count = COALESCE(NULLIF((SELECT count(*) FROM (
            SELECT instance_id FROM tenant_study_upload_instances WHERE upload_id = CAST(:id AS uuid) AND NOT refused
            UNION SELECT unnest(CAST(:stored AS text[]))
            UNION SELECT found.id FROM unnest(CAST(:found AS text[])) found (id) WHERE NOT EXISTS (
                SELECT 1 FROM tenant_study_upload_instances held WHERE held.instance_id = found.id)
        ) own WHERE NOT (own.instance_id = ANY(CAST(:dropped AS text[])))), 0), instance_count),
    open_requests = CASE WHEN CAST(:to_status AS text) = 'receiving' THEN GREATEST(open_requests + CAST(:requests AS integer), 0) ELSE 0 END,
    accepted_requests = accepted_requests + GREATEST(CAST(:requests AS integer), 0),
    lease_until = CASE WHEN status = :to_status
        THEN GREATEST(lease_until, CAST(:lease_until AS timestamptz)) ELSE CAST(:lease_until AS timestamptz) END,
    uncertain_until = CASE WHEN CAST(:to_status AS text) = 'receiving'
        THEN GREATEST(uncertain_until, CASE WHEN CAST(:uncertain AS boolean) THEN CAST(:lease_until AS timestamptz) END) END
WHERE id = CAST(:id AS uuid) AND status = ANY(CAST(:from_statuses AS text[]))
  AND (CAST(:requests AS integer) <= 0 OR expires_at > :at)
  AND (CAST(:to_status AS text) <> 'purging' OR status = 'purging' OR expires_at <= :at)
  AND ((CAST(:closed_reason AS text) <> 'abandoned' AND CAST(:to_status AS text) <> 'claimed') OR instance_count = 0)
  AND (CAST(:to_status AS text) <> 'live' OR instance_count > 0 OR cardinality(CAST(:stored AS text[])) + cardinality(CAST(:found AS text[])) > 0)
  AND (CAST(:epoch AS timestamptz) IS NULL OR status_changed_at = :epoch)
  AND (CAST(:settled_after AS integer) IS NULL OR (open_requests = 0 AND accepted_requests = :settled_after AND uncertain_until IS NULL))
  AND (NOT CAST(:idle AS boolean) OR lease_until IS NULL OR lease_until <= :at)
RETURNING ` + studyUploadColumns + `
), forgotten AS (
    DELETE FROM tenant_study_upload_instances own USING changed
    WHERE own.upload_id = changed.id AND NOT own.refused
      AND (changed.status = 'closed' OR own.instance_id = ANY(CAST(:dropped AS text[])))
), recorded AS (
    INSERT INTO tenant_study_upload_instances (upload_id, instance_id)
    SELECT DISTINCT changed.id, unnest(CAST(:stored AS text[])) FROM changed
    ON CONFLICT (instance_id) DO UPDATE SET upload_id = EXCLUDED.upload_id, refused = false
        WHERE tenant_study_upload_instances.refused
), adopted AS (
    INSERT INTO tenant_study_upload_instances (upload_id, instance_id)
    SELECT DISTINCT changed.id, unnest(CAST(:found AS text[])) FROM changed
    ON CONFLICT DO NOTHING
)
SELECT * FROM changed`

const selectUploadInstancesSQL = `
SELECT instance_id FROM tenant_study_upload_instances
WHERE upload_id = CAST(:upload_id AS uuid) AND refused = :refused`

const refuseInstancesSQL = `
INSERT INTO tenant_study_upload_instances (upload_id, instance_id, refused)
SELECT DISTINCT CAST(:upload_id AS uuid), unnest(CAST(:instance_ids AS text[])), true
ON CONFLICT (instance_id) DO UPDATE SET upload_id = EXCLUDED.upload_id, refused = true
WHERE tenant_study_upload_instances.refused OR tenant_study_upload_instances.upload_id = EXCLUDED.upload_id`

// Not while an upload of the study receives instances: one of them may be a
// refused one sent again, not recorded yet.
const leaseRefusedDeletionSQL = `
UPDATE tenant_study_uploads upload SET deleting_until = CAST(:until AS timestamptz)
WHERE upload.id = CAST(:upload_id AS uuid) AND (upload.deleting_until IS NULL OR upload.deleting_until <= :at)
  AND NOT EXISTS (
    SELECT 1 FROM tenant_study_uploads other
    WHERE other.study_instance_uid = upload.study_instance_uid AND other.status = 'receiving'
  )
RETURNING ` + studyUploadColumns

const forgetRefusedInstancesSQL = `
WITH forgotten AS (
    DELETE FROM tenant_study_upload_instances
    WHERE upload_id = CAST(:upload_id AS uuid) AND refused AND instance_id = ANY(CAST(:instance_ids AS text[]))
)
UPDATE tenant_study_uploads SET deleting_until = NULL WHERE id = CAST(:upload_id AS uuid)`

const selectRefusingUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE id IN (SELECT upload_id FROM tenant_study_upload_instances WHERE refused) AND NOT (id = ANY(CAST(:skip AS uuid[])))
ORDER BY uploaded_at, id
LIMIT :limit`

const listUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE tenant_id = :tenant_id AND deleted_at IS NULL AND status IN ('claimed', 'receiving', 'live') AND instance_count > 0
  AND (CAST(:user_id AS text) = '' OR uploaded_by_user_id = :user_id)
ORDER BY uploaded_at DESC, id`

// Any closed upload whose study no tenant owns counts, for good: were its
// study to arrive again, an unfiltered search would show it. The filtered
// search costs two indexed queries (about 1 ms) a page of 100 results; this
// one stops at the first hidden upload (28 ms at worst with 20000 uploads).
const hiddenUploadsSQL = `
SELECT EXISTS (
    SELECT 1 FROM tenant_study_uploads upload
    WHERE upload.closed_reason IS DISTINCT FROM 'promoted'
      AND NOT (upload.status IN ('claimed', 'receiving', 'live')
        AND upload.tenant_id = :tenant_id AND (CAST(:view_all AS boolean) OR upload.uploaded_by_user_id = :user_id))
      AND NOT EXISTS (SELECT 1 FROM orthanc_tenant_studies owned WHERE owned.study_instance_uid = upload.study_instance_uid)
)`

const selectExpiredUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE status = 'live' AND expires_at <= :now AND NOT (id = ANY(CAST(:skip AS uuid[])))
ORDER BY expires_at, id
LIMIT :limit`

const selectAbandonedUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE status = 'claimed' AND uploaded_at <= :started_before AND NOT (id = ANY(CAST(:skip AS uuid[])))
ORDER BY uploaded_at, id
LIMIT :limit`

const selectIdleUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE status = 'receiving' AND lease_until <= :now AND NOT (id = ANY(CAST(:skip AS uuid[])))
ORDER BY lease_until, id
LIMIT :limit`

const selectPurgingUploadsSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE status = 'purging' AND lease_until <= :now AND NOT (id = ANY(CAST(:skip AS uuid[])))
ORDER BY lease_until, id
LIMIT :limit`

// Overdue: the retention job should have moved these on at its last pass.
const countUploadsSQL = `
SELECT status, count(*) AS uploads, count(*) FILTER (WHERE
    (status = 'purging' AND status_changed_at < :sweep_before)
    OR (status = 'receiving' AND lease_until < :sweep_before)
    OR (status = 'live' AND expires_at < :sweep_before)
    OR (status = 'claimed' AND uploaded_at < :claimed_before)
) AS overdue
FROM tenant_study_uploads
GROUP BY status`

const selectTenantUploadsAnyStateSQL = `
SELECT ` + studyUploadColumns + `
FROM tenant_study_uploads
WHERE tenant_id = :tenant_id AND study_instance_uid = ANY(CAST(:study_instance_uids AS text[]))
ORDER BY uploaded_at DESC, id`

func (repository *OrthancStudyUploadRepository) selectUploads(query string, arguments map[string]interface{}) ([]entity.StudyUpload, error) {
	uploads := []entity.StudyUpload{}
	if err := repository.PostgresSQLDBHandlerInterface.Query(query, arguments, &uploads); err != nil {
		log.Println(err)
		return nil, err
	}
	return uploads, nil
}

// SelectTenantUploadsAnyState returns the tenant's uploads of the studies, open
// or closed, newest first (a closed upload keeps its row, and its results stay
// private).
func (repository *OrthancStudyUploadRepository) SelectTenantUploadsAnyState(ctx context.Context, tenantID string, studyInstanceUIDs []string) ([]entity.StudyUpload, error) {
	if tenantID == "" || len(studyInstanceUIDs) == 0 {
		return []entity.StudyUpload{}, nil
	}
	return repository.selectUploads(selectTenantUploadsAnyStateSQL, map[string]interface{}{
		"tenant_id":           tenantID,
		"study_instance_uids": pq.Array(studyInstanceUIDs),
	})
}

// SelectOpenUploads returns the open uploads of the studies, any tenant.
func (repository *OrthancStudyUploadRepository) SelectOpenUploads(ctx context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error) {
	if len(studyInstanceUIDs) == 0 {
		return []entity.StudyUpload{}, nil
	}
	return repository.selectUploads(selectOpenUploadsSQL, map[string]interface{}{"study_instance_uids": pq.Array(studyInstanceUIDs)})
}

// SelectPrivateUploads returns the uploads, open or closed, that keep the
// studies private while no tenant owns them.
func (repository *OrthancStudyUploadRepository) SelectPrivateUploads(ctx context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error) {
	if len(studyInstanceUIDs) == 0 {
		return []entity.StudyUpload{}, nil
	}
	return repository.selectUploads(selectPrivateUploadsSQL, map[string]interface{}{"study_instance_uids": pq.Array(studyInstanceUIDs)})
}

// IsLiveTenantUpload reports whether the study is a readable upload of the
// tenant. The AI usage log uses it to check a viewer's upload-autorun claim.
func (repository *OrthancStudyUploadRepository) IsLiveTenantUpload(ctx context.Context, tenantID, studyInstanceUID string) (bool, error) {
	if tenantID == "" || studyInstanceUID == "" {
		return false, nil
	}
	uploads, err := repository.SelectOpenUploads(ctx, []string{studyInstanceUID})
	if err != nil {
		return false, err
	}
	for _, upload := range uploads {
		if upload.TenantID == tenantID && upload.Readable() {
			return true, nil
		}
	}
	return false, nil
}

// ClaimUpload records a new upload of the study, or returns the one that
// already holds it. When that one was closed meanwhile and holds nothing any
// more, it returns entity.ErrUploadTransitionLost: claim again.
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
	open, err := repository.SelectOpenUploads(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return entity.StudyUpload{}, false, err
	}
	if len(open) > 0 {
		return open[0], false, nil
	}
	closed, err := repository.SelectTenantUploadsAnyState(ctx, upload.TenantID, []string{upload.StudyInstanceUID})
	if err != nil {
		return entity.StudyUpload{}, false, err
	}
	for _, held := range closed {
		if held.HoldsStudyFrom(upload.UploadedByUserID) {
			return held, false, nil
		}
	}
	return entity.StudyUpload{}, false, entity.ErrUploadTransitionLost
}

// TransitionUpload applies a change the transition table allows, if the upload
// still is in one of the expected states.
func (repository *OrthancStudyUploadRepository) TransitionUpload(ctx context.Context, change entity.UploadTransition) (entity.StudyUpload, error) {
	if err := change.Validate(); err != nil {
		log.Printf("[study-uploads] upload %s: %v", change.ID, err)
		return entity.StudyUpload{}, err
	}
	from := make([]string, 0, len(change.From))
	for _, status := range change.From {
		from = append(from, string(status))
	}
	var changed entity.StudyUpload
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(transitionUploadSQL, map[string]interface{}{
		"id":            change.ID,
		"from_statuses": pq.Array(from),
		"to_status":     string(change.To),
		"closed_reason": string(change.Reason),
		"at":            change.At,
		"stored":        pq.Array(append([]string{}, change.Stored...)),
		"found":         pq.Array(append([]string{}, change.Found...)),
		"dropped":       pq.Array(append([]string{}, change.Dropped...)),
		"epoch":         change.Epoch,
		"requests":      change.Requests,
		"lease_until":   change.Lease(),
		"uncertain":     change.Uncertain,
		"settled_after": change.SettledAfter,
		"idle":          change.Idle,
	}, &changed)
	if errors.Is(err, sql.ErrNoRows) {
		return entity.StudyUpload{}, entity.ErrUploadTransitionLost
	}
	if err != nil {
		log.Println(err)
		return entity.StudyUpload{}, err
	}
	return changed, nil
}

// SelectUploadInstances returns the instances the upload stored, or refused.
func (repository *OrthancStudyUploadRepository) SelectUploadInstances(ctx context.Context, uploadID string, refused bool) ([]string, error) {
	ids := []string{}
	if err := repository.PostgresSQLDBHandlerInterface.Query(selectUploadInstancesSQL, map[string]interface{}{"upload_id": uploadID, "refused": refused}, &ids); err != nil {
		log.Println(err)
		return nil, err
	}
	return ids, nil
}

// RefuseInstances records instances stored after the upload ended, but those
// another upload has.
func (repository *OrthancStudyUploadRepository) RefuseInstances(ctx context.Context, uploadID string, instanceIDs []string) error {
	_, err := repository.PostgresSQLDBHandlerInterface.Execute(refuseInstancesSQL, map[string]interface{}{"upload_id": uploadID, "instance_ids": pq.Array(instanceIDs)})
	return err
}

// LeaseRefusedDeletion reserves the deletion of the upload's refused instances
// until then. It returns false while another one is under way, or an upload of
// the study is receiving instances.
func (repository *OrthancStudyUploadRepository) LeaseRefusedDeletion(ctx context.Context, uploadID string, at, until time.Time) (bool, error) {
	leased, err := repository.selectUploads(leaseRefusedDeletionSQL, map[string]interface{}{"upload_id": uploadID, "at": at, "until": until})
	return len(leased) > 0, err
}

// ForgetRefusedInstances forgets refused instances and ends their deletion.
func (repository *OrthancStudyUploadRepository) ForgetRefusedInstances(ctx context.Context, uploadID string, instanceIDs []string) error {
	_, err := repository.PostgresSQLDBHandlerInterface.Execute(forgetRefusedInstancesSQL, map[string]interface{}{"upload_id": uploadID, "instance_ids": pq.Array(instanceIDs)})
	return err
}

// SelectRefusingUploads returns the uploads with refused instances.
func (repository *OrthancStudyUploadRepository) SelectRefusingUploads(ctx context.Context, limit int, skip []string) ([]entity.StudyUpload, error) {
	return repository.selectUploads(selectRefusingUploadsSQL, map[string]interface{}{"limit": limit, "skip": pq.Array(append([]string{}, skip...))})
}

// ListUploads returns the tenant's readable uploads, the user's only unless
// userID is empty.
func (repository *OrthancStudyUploadRepository) ListUploads(ctx context.Context, tenantID, userID string) ([]entity.StudyUpload, error) {
	if tenantID == "" {
		return []entity.StudyUpload{}, nil
	}
	return repository.selectUploads(listUploadsSQL, map[string]interface{}{"tenant_id": tenantID, "user_id": userID})
}

// HasUploadsHiddenFrom reports whether an unowned study is private to someone
// else, or its upload is purging or closed.
func (repository *OrthancStudyUploadRepository) HasUploadsHiddenFrom(ctx context.Context, tenantID, userID string, viewAll bool) (bool, error) {
	var hidden []bool
	if err := repository.PostgresSQLDBHandlerInterface.Query(hiddenUploadsSQL, map[string]interface{}{
		"tenant_id": tenantID, "user_id": userID, "view_all": viewAll,
	}, &hidden); err != nil {
		log.Println(err)
		return true, err
	}
	return len(hidden) != 1 || hidden[0], nil
}

// SelectExpiredUploads returns live uploads expired at now.
func (repository *OrthancStudyUploadRepository) SelectExpiredUploads(ctx context.Context, now time.Time, limit int, skip []string) ([]entity.StudyUpload, error) {
	return repository.selectUploads(selectExpiredUploadsSQL, map[string]interface{}{"now": now, "limit": limit, "skip": pq.Array(append([]string{}, skip...))})
}

// SelectAbandonedUploads returns claimed uploads that started at or before startedBefore.
func (repository *OrthancStudyUploadRepository) SelectAbandonedUploads(ctx context.Context, startedBefore time.Time, limit int, skip []string) ([]entity.StudyUpload, error) {
	return repository.selectUploads(selectAbandonedUploadsSQL, map[string]interface{}{"started_before": startedBefore, "limit": limit, "skip": pq.Array(append([]string{}, skip...))})
}

// SelectIdleUploads returns uploads left in receiving.
func (repository *OrthancStudyUploadRepository) SelectIdleUploads(ctx context.Context, now time.Time, limit int, skip []string) ([]entity.StudyUpload, error) {
	return repository.selectUploads(selectIdleUploadsSQL, map[string]interface{}{"now": now, "limit": limit, "skip": pq.Array(append([]string{}, skip...))})
}

// SelectPurgingUploads returns purges that failed or were interrupted.
func (repository *OrthancStudyUploadRepository) SelectPurgingUploads(ctx context.Context, now time.Time, limit int, skip []string) ([]entity.StudyUpload, error) {
	return repository.selectUploads(selectPurgingUploadsSQL, map[string]interface{}{"now": now, "limit": limit, "skip": pq.Array(append([]string{}, skip...))})
}

// CountUploadsByStatus counts the uploads in each state.
func (repository *OrthancStudyUploadRepository) CountUploadsByStatus(ctx context.Context, now time.Time) ([]entity.UploadStateCount, error) {
	counts := []entity.UploadStateCount{}
	sweepBefore := now.Add(-entity.UploadSweepInterval)
	if err := repository.PostgresSQLDBHandlerInterface.Query(countUploadsSQL, map[string]interface{}{
		"sweep_before":   sweepBefore,
		"claimed_before": sweepBefore.Add(-entity.AbandonedUploadAge),
	}, &counts); err != nil {
		log.Println(err)
		return nil, err
	}
	return counts, nil
}

var _ repository.OrthancStudyUploadRepositoryInterface = (*OrthancStudyUploadRepository)(nil)
