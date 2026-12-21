package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository/uploadtest"
)

// modifyOrthanc adds POST /studies/{id}/modify to retentionOrthanc.
type modifyOrthanc struct {
	*retentionOrthanc
	mu       sync.Mutex
	modified map[string]map[string]interface{}
}

func (orthanc *modifyOrthanc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/modify") {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/studies/"), "/modify")
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		orthanc.mu.Lock()
		orthanc.modified[id] = body
		orthanc.mu.Unlock()
		_, _ = w.Write([]byte(`{"ID":"` + id + `"}`))
		return
	}
	orthanc.retentionOrthanc.ServeHTTP(w, r)
}

func TestChangeModalityOfAnUploadedStudy(t *testing.T) {
	const study = "1.2.826.0.1.3680043.10.543.97"
	cases := []struct {
		name         string
		userID       string
		viewAll      bool
		tenantID     string
		modality     string
		instances    int
		ownedBy      string
		wantErr      error
		wantModified bool
	}{
		{name: "uploader changes it", userID: "uploader", tenantID: "tenant-a", modality: "us", instances: 2, wantModified: true},
		{name: "viewer of all uploads changes it", userID: "admin", viewAll: true, tenantID: "tenant-a", modality: "XA", instances: 2, wantModified: true},
		{name: "another user cannot", userID: "other", tenantID: "tenant-a", modality: "US", instances: 2, wantErr: ErrUploadNotFound},
		{name: "another tenant cannot, even with view all", userID: "uploader", viewAll: true, tenantID: "tenant-b", modality: "US", instances: 2, wantErr: ErrUploadNotFound},
		{name: "unknown exam type", userID: "uploader", tenantID: "tenant-a", modality: "PT", instances: 2, wantErr: ErrUploadModalityInvalid},
		{name: "study a tenant owns", userID: "uploader", tenantID: "tenant-a", modality: "US", instances: 2, ownedBy: "tenant-b", wantErr: ErrUploadNotChangeable},
		{name: "study holding other instances", userID: "uploader", tenantID: "tenant-a", modality: "US", instances: 5, wantErr: ErrUploadNotChangeable},
		{name: "study gone from Orthanc", userID: "uploader", tenantID: "tenant-a", modality: "US", wantErr: ErrUploadNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orthanc := &modifyOrthanc{
				retentionOrthanc: &retentionOrthanc{studies: map[string]string{}, instances: map[string]int{}},
				modified:         map[string]map[string]interface{}{},
			}
			if tc.instances > 0 {
				orthanc.studies["o-1"] = study
				orthanc.instances["o-1"] = tc.instances
			}
			server := httptest.NewServer(orthanc)
			defer server.Close()
			owners := newSyncStore()
			if tc.ownedBy != "" {
				require.NoError(t, owners.InsertTenantStudy(context.Background(), tc.ownedBy, study))
			}
			uploads := &uploadtest.Memory{}
			uploads.Add(entity.StudyUpload{ID: "u-1", TenantID: "tenant-a", UploadedByUserID: "uploader", StudyInstanceUID: study, InstanceCount: 2, ExpiresAt: time.Now().Add(time.Hour)})
			audit := &auditSink{}
			changer := &UploadModality{Uploads: uploads, Owners: owners, OrthancBaseURL: server.URL, Audit: audit}

			err := changer.ChangeModality(context.Background(), tc.tenantID, tc.userID, tc.viewAll, study, tc.modality)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Empty(t, orthanc.modified)
				require.Empty(t, audit.events)
				return
			}
			require.NoError(t, err)
			require.Len(t, orthanc.modified, 1)
			body := orthanc.modified["o-1"]
			require.Equal(t, map[string]interface{}{"Modality": strings.ToUpper(tc.modality)}, body["Replace"])
			require.Equal(t, []interface{}{"StudyInstanceUID"}, body["Keep"], "the study keeps its UID")
			require.Equal(t, false, body["KeepSource"], "the original instances are replaced")
			require.Equal(t, true, body["Force"])
			require.Len(t, audit.events, 1)
			require.Equal(t, UploadEventModalityChanged, audit.events[0].Event)
			encoded, _ := json.Marshal(audit.events[0])
			require.NotContains(t, string(encoded), study, "audit entries carry no study UID")
		})
	}
}
