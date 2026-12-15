package repository

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/elastic/go-elasticsearch/v8/typedapi/cat/indices"
	"github.com/elastic/go-elasticsearch/v8/typedapi/core/index"
	"github.com/elastic/go-elasticsearch/v8/typedapi/core/search"

	"api-pacs/infrastructures/database/elasticsearch/types"
	"api-pacs/internal/logredact"
	repositoryTypes "api-pacs/module/elasticsearch/infrastructure/repository/types"
)

type recordingIndexer struct {
	documents map[string]string
}

func clearAuditValue(value interface{}, forbiddenStrings map[string]struct{}) (interface{}, bool) {
	switch value := value.(type) {
	case map[string]interface{}:
		for _, child := range value {
			if clear, found := clearAuditValue(child, forbiddenStrings); found {
				return clear, true
			}
		}
	case []interface{}:
		for _, child := range value {
			if clear, found := clearAuditValue(child, forbiddenStrings); found {
				return clear, true
			}
		}
	case string:
		for forbidden := range forbiddenStrings {
			if strings.Contains(value, forbidden) {
				return forbidden, true
			}
		}
	case float64:
		return value, value == 71
	}
	return nil, false
}

func (r *recordingIndexer) GetAllIndices() (indices.Response, error) { return nil, nil }

func (r *recordingIndexer) IndexDocument(_ context.Context, name string, document interface{}) (*index.Response, error) {
	raw, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	r.documents[name] = string(raw)
	return &index.Response{}, nil
}

func (r *recordingIndexer) SearchDocuments(context.Context, types.SearchDocument) (*search.Response, error) {
	return nil, nil
}

// No audit index may receive a name, a licence number, a patient ID or a
// DICOM UID in clear: each is stored as its tenant pseudonym. User emails stay
// in clear so admins can read who did what.
func TestAuditLogsStorePseudonymsOnly(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	indexer := &recordingIndexer{documents: map[string]string{}}
	repository := &ElasticsearchCommandRepository{ElasticsearchDBHandlerInterface: indexer}
	ctx := context.Background()
	const (
		tenant      = "tenant-a"
		email       = "jane.doctor@hospital.example"
		displayName = "Jane Doctor"
		license     = "LIC-778899"
		patient     = "MRN-0042"
		study       = "1.2.826.0.1.3680043.8.498.11"
		series      = "1.2.826.0.1.3680043.8.498.12"
		custom      = "1.2.826.0.1.3680043.8.498.13"
		sop         = "1.2.826.0.1.3680043.8.498.14"
	)
	calls := []func() error{
		func() error {
			_, err := repository.InsertAdminInviteLog(ctx, repositoryTypes.CreateAdminInviteLog{TenantID: tenant, Email: email})
			return err
		},
		func() error {
			_, err := repository.InsertAdminMemberLog(ctx, repositoryTypes.CreateAdminMemberLog{TenantID: tenant, Email: email, Name: displayName, LicenseNo: license})
			return err
		},
		func() error {
			_, err := repository.InsertGetModalityStudyLog(ctx, repositoryTypes.CreateGetModalityStudyLog{TenantID: tenant, Email: email, Name: displayName})
			return err
		},
		func() error {
			_, err := repository.InsertLoginLog(ctx, repositoryTypes.CreateLoginLog{TenantID: tenant, Email: email, Name: displayName})
			return err
		},
		func() error {
			_, err := repository.InsertPredictInferenceModelLog(ctx, repositoryTypes.CreatePredictInferenceModelLog{
				TenantID: tenant, Email: email, Name: displayName, StudyInstanceUID: study, SeriesInstanceUIDs: []string{series},
				AdditionalMetadata: map[string]interface{}{"patient_age": 71},
			})
			return err
		},
		func() error {
			_, err := repository.InsertRetrieveStudyLog(ctx, repositoryTypes.CreateRetrieveStudyLog{TenantID: tenant, Email: email, Name: displayName, StudyInstanceUID: study})
			return err
		},
		func() error {
			_, err := repository.InsertSignedConsentLog(ctx, repositoryTypes.CreateSignedConsentLog{TenantID: tenant, Email: email})
			return err
		},
		func() error {
			_, err := repository.InsertStoredCustomSeriesLog(ctx, repositoryTypes.CreateStoredCustomSeriesLog{
				TenantID: tenant, Email: email, Name: displayName, StudyInstanceUID: study, SeriesInstanceUIDs: []string{series},
				PatientID: patient, CustomSeriesInstanceUID: custom, CustomSOPInstanceUID: sop,
			})
			return err
		},
	}
	for _, call := range calls {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	if len(indexer.documents) != 8 {
		t.Fatalf("indexed %d audit logs, want 8", len(indexer.documents))
	}
	forbiddenStrings := map[string]struct{}{
		displayName: {}, license: {}, patient: {}, study: {}, series: {}, custom: {}, sop: {},
	}
	for indexName, document := range indexer.documents {
		var payload interface{}
		if err := json.Unmarshal([]byte(document), &payload); err != nil {
			t.Fatalf("decode %s audit document: %v", indexName, err)
		}
		if clear, found := clearAuditValue(payload, forbiddenStrings); found {
			t.Errorf("%s holds %q in clear: %s", indexName, clear, document)
		}
	}
	for name, document := range indexer.documents {
		if !strings.Contains(document, `"`+email+`"`) {
			t.Errorf("%s does not hold the user email in clear: %s", name, document)
		}
	}
	if !strings.Contains(indexer.documents["retrieved_studies"], logredact.Pseudonym(tenant, logredact.KindStudy, study)) {
		t.Errorf("retrieved_studies does not hold the study pseudonym")
	}
	if !strings.Contains(indexer.documents["predict_inference_models"], `"patient_age":"[redacted]"`) {
		t.Errorf("predict_inference_models lost the metadata names: %s", indexer.documents["predict_inference_models"])
	}
}
