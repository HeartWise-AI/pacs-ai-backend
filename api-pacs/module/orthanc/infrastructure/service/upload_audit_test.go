package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/elastic/go-elasticsearch/v8/typedapi/core/index"

	"api-pacs/internal/logredact"
)

type channelIndexer chan string

func (c channelIndexer) IndexDocument(_ context.Context, _ string, document interface{}) (*index.Response, error) {
	raw, _ := json.Marshal(document)
	c <- string(raw)
	return &index.Response{}, nil
}

func TestUploadAuditStoresTheTenantStudyPseudonym(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	indexed := make(channelIndexer, 1)
	audit := &ElasticsearchUploadAudit{Indexer: indexed}
	const study = "1.2.826.0.1.3680043.8.498.21"

	audit.LogUpload(context.Background(), UploadAuditEvent{
		Event: UploadEventStored, TenantID: "tenant-a", UserID: "u1", UploadID: "up1",
		StudyHash: StudyUIDHash(study), StudyPseudonym: StudyPseudonym("tenant-a", study), InstanceCount: 3,
	})

	select {
	case document := <-indexed:
		if strings.Contains(document, study) {
			t.Fatalf("upload audit holds the study UID: %s", document)
		}
		want := logredact.Pseudonym("tenant-a", logredact.KindStudy, study)
		if !strings.Contains(document, `"study_hash":"`+want+`"`) {
			t.Fatalf("upload audit study_hash is not the tenant pseudonym: %s", document)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no audit entry indexed")
	}
}
