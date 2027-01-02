package entity

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// StudyUpload is a study a user stored through the gateway's DICOMweb
// STOW-RS (table tenant_study_uploads). It is private to its uploader (and
// to users holding uploads.view_all in the tenant) until it expires. Its state
// is Status; see StudyUploadStatus.go for the transitions.
type StudyUpload struct {
	ID               string    `db:"id"`
	TenantID         string    `db:"tenant_id"`
	StudyInstanceUID string    `db:"study_instance_uid"`
	UploadedByUserID string    `db:"uploaded_by_user_id"`
	UploadedByName   string    `db:"uploaded_by_name"`
	UploadedAt       time.Time `db:"uploaded_at"`
	ExpiresAt        time.Time `db:"expires_at"`
	// InstanceCount is how many instances the upload's requests stored
	// (tenant_study_upload_instances).
	InstanceCount int `db:"instance_count"`
	// DeletedAt is when the upload was closed, for whatever reason.
	DeletedAt       *time.Time         `db:"deleted_at"`
	Status          UploadStatus       `db:"status"`
	ClosedReason    UploadClosedReason `db:"closed_reason"`
	StatusChangedAt time.Time          `db:"status_changed_at"`
	// OpenRequests counts the STOW-RS requests storing instances now,
	// AcceptedRequests those ever accepted.
	OpenRequests     int `db:"open_requests"`
	AcceptedRequests int `db:"accepted_requests"`
	// LeaseUntil is when an upload left in receiving or purging may be taken
	// over by the retention job. Set in those states only.
	LeaseUntil *time.Time `db:"lease_until"`
	// UncertainUntil: a request ended without telling what it stored, so the
	// upload is settled by the retention job only. Set in receiving only.
	UncertainUntil *time.Time `db:"uncertain_until"`
}

// Deleting reports whether instances of the study may be being deleted from
// Orthanc on the upload's behalf.
func (upload StudyUpload) Deleting(now time.Time) bool {
	return upload.Status == UploadPurging && upload.LeaseUntil != nil && upload.LeaseUntil.After(now)
}

// IsBy reports whether the upload is the user's in the tenant.
func (upload StudyUpload) IsBy(tenantID, userID string) bool {
	return upload.TenantID == tenantID && upload.UploadedByUserID == userID && userID != ""
}

// AbandonedUploadAge is how long a first upload that stored nothing keeps its
// study UID before another user may upload it.
const AbandonedUploadAge = time.Hour

// Abandoned reports whether the upload stored nothing, started more than
// AbandonedUploadAge before now and has no request in flight.
func (upload StudyUpload) Abandoned(now time.Time) bool {
	idle := upload.Status == UploadClaimed ||
		(upload.Status == UploadReceiving && upload.LeaseUntil != nil && !upload.LeaseUntil.After(now))
	return idle && upload.InstanceCount == 0 && !upload.UploadedAt.After(now.Add(-AbandonedUploadAge))
}

// UploadSettleAfter is how long after its last request ended an upload is
// taken as finished. STOW-RS has no "last request" mark: a client sending an
// exam in several requests leaves the upload live between two of them. Models
// start only once no request was accepted for this long.
var UploadSettleAfter = 5 * time.Second

// Finished reports whether the upload holds everything its client sent: it
// is live (every instance stored is recorded), no request is storing, none
// ended without telling what it stored, and none ended within
// UploadSettleAfter. Never true while instances are written or deleted.
func (upload StudyUpload) Finished(now time.Time) bool {
	return upload.Status == UploadLive && upload.OpenRequests == 0 && upload.UncertainUntil == nil &&
		!upload.StatusChangedAt.After(now.Add(-UploadSettleAfter))
}

// Accepts reports whether the upload takes more instances at now.
func (upload StudyUpload) Accepts(now time.Time) bool {
	return UploadReceiving.reachableFrom(upload.Status) && upload.ExpiresAt.After(now)
}

// HoldsStudyFrom reports whether the closed upload keeps the study from
// another user of its tenant: it stored something, and its AI results are its
// uploader's.
func (upload StudyUpload) HoldsStudyFrom(userID string) bool {
	return upload.Status == UploadClosed && upload.UploadedByUserID != userID &&
		upload.ClosedReason != UploadClosedAbandoned && upload.ClosedReason != UploadClosedPromoted
}

// Readable reports whether an upload in this state may be shown to its viewers.
// A purging or closed upload is gone for everyone.
func (upload StudyUpload) Readable() bool {
	switch upload.Status {
	case UploadClaimed, UploadReceiving, UploadLive:
		return true
	default:
		return false
	}
}

// UploadRetentionEnv sets how many days an upload is kept after its first
// instance arrived.
const UploadRetentionEnv = "UPLOAD_RETENTION_DAYS"

// DefaultUploadRetentionDays applies when UPLOAD_RETENTION_DAYS is unset or invalid.
const DefaultUploadRetentionDays = 30

// UploadRetention returns the retention of uploads.
func UploadRetention() time.Duration {
	days := DefaultUploadRetentionDays
	if value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(UploadRetentionEnv))); err == nil && value > 0 {
		days = value
	}
	return time.Duration(days) * 24 * time.Hour
}
