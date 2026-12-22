package service

import (
	"context"
	"log"
	"time"

	"github.com/elastic/go-elasticsearch/v8/typedapi/core/index"

	"api-pacs/internal/logredact"
)

// Upload audit events.
const (
	UploadEventStored         = "study_upload"
	UploadEventExpiredDeleted = "study_upload_expired_deleted"
	// UploadEventExpiredKept closes an expired upload without deleting the
	// study: a tenant owns it, or it holds instances the upload did not store.
	UploadEventExpiredKept = "study_upload_expired_kept"
	// UploadEventExpiredMissing closes an expired upload whose study is gone.
	UploadEventExpiredMissing = "study_upload_expired_missing"
	// UploadEventAbandoned closes a first upload that stored nothing for an hour.
	UploadEventAbandoned = "study_upload_abandoned"
	// UploadEventRefused: the upload ended before a request did. The request
	// was refused; what it may have stored stays private.
	UploadEventRefused = "study_upload_refused"
)

// UploadAuditEvent is one audit entry about a DICOMweb upload. It carries no
// patient identifier: the study is named by a keyed hash of its UID.
type UploadAuditEvent struct {
	Event     string
	TenantID  string
	UserID    string
	UploadID  string
	StudyHash string
	// StudyPseudonym names the study in Elasticsearch: the tenant pseudonym
	// every audit and AI usage log uses (StudyPseudonym). The service log
	// keeps the short StudyHash.
	StudyPseudonym string
	InstanceCount  int
	InstancesAdded int
	Reason         string
}

// UploadAuditLogger records upload audit entries.
type UploadAuditLogger interface {
	LogUpload(ctx context.Context, event UploadAuditEvent)
}

// StudyUIDHash names a study in logs without its UID.
func StudyUIDHash(studyInstanceUID string) string {
	return logredact.Hash(studyInstanceUID)
}

// DocumentIndexer indexes one audit document.
type DocumentIndexer interface {
	IndexDocument(ctx context.Context, index string, document interface{}) (*index.Response, error)
}

// UploadAuditIndex is the Elasticsearch index of upload audit entries. The
// api_pacs role must be allowed to write it (elasticsearch/setup-security.sh).
const UploadAuditIndex = "study_uploads"

type uploadAuditDocument struct {
	Event          string `json:"event"`
	TenantID       string `json:"tenant_id"`
	UserID         string `json:"user_id"`
	UploadID       string `json:"upload_id"`
	StudyHash      string `json:"study_hash"`
	InstanceCount  int    `json:"instance_count"`
	InstancesAdded int    `json:"instances_added"`
	Reason         string `json:"reason,omitempty"`
	Timestamp      uint   `json:"timestamp"`
}

// ElasticsearchUploadAudit writes upload audit entries to Elasticsearch, like
// the other audit logs, and to the service log. A failed write is logged and
// never fails the upload.
type ElasticsearchUploadAudit struct {
	Indexer DocumentIndexer
}

// LogUpload records the event.
func (audit *ElasticsearchUploadAudit) LogUpload(ctx context.Context, event UploadAuditEvent) {
	log.Printf("[study-uploads] %s tenant=%s user=%s upload=%s study=%s instances=%d added=%d %s",
		event.Event, event.TenantID, event.UserID, event.UploadID, event.StudyHash, event.InstanceCount, event.InstancesAdded, event.Reason)
	if audit == nil || audit.Indexer == nil {
		return
	}
	document := uploadAuditDocument{
		Event:          event.Event,
		TenantID:       event.TenantID,
		UserID:         event.UserID,
		UploadID:       event.UploadID,
		StudyHash:      auditStudyHash(event),
		InstanceCount:  event.InstanceCount,
		InstancesAdded: event.InstancesAdded,
		Reason:         event.Reason,
		Timestamp:      uint(time.Now().Unix()),
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := audit.Indexer.IndexDocument(ctx, UploadAuditIndex, document); err != nil {
			log.Printf("[study-uploads] cannot write the audit entry of upload %s: %v", event.UploadID, err)
		}
	}()
}

// StudyPseudonym is the study's tenant pseudonym (logredact.Pseudonym).
func StudyPseudonym(tenantID, studyInstanceUID string) string {
	return logredact.Pseudonym(tenantID, logredact.KindStudy, studyInstanceUID)
}

// auditStudyHash is the study name stored in Elasticsearch.
func auditStudyHash(event UploadAuditEvent) string {
	if event.StudyPseudonym != "" {
		return event.StudyPseudonym
	}
	return event.StudyHash
}
