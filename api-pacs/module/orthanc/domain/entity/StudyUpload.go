package entity

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// StudyUpload is a study a user stored through the gateway's DICOMweb
// STOW-RS (table tenant_study_uploads). It is private to its uploader (and
// to users holding uploads.view_all in the tenant) until it expires.
type StudyUpload struct {
	ID               string     `db:"id"`
	TenantID         string     `db:"tenant_id"`
	StudyInstanceUID string     `db:"study_instance_uid"`
	UploadedByUserID string     `db:"uploaded_by_user_id"`
	UploadedByName   string     `db:"uploaded_by_name"`
	UploadedAt       time.Time  `db:"uploaded_at"`
	ExpiresAt        time.Time  `db:"expires_at"`
	InstanceCount    int        `db:"instance_count"`
	DeletedAt        *time.Time `db:"deleted_at"`
}

// IsBy reports whether the upload is the user's in the tenant.
func (upload StudyUpload) IsBy(tenantID, userID string) bool {
	return upload.TenantID == tenantID && upload.UploadedByUserID == userID && userID != ""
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
