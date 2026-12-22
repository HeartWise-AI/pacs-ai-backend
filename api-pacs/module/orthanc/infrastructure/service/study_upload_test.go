package service

import (
	dicomUtils "api-pacs/internal/dicom"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository/uploadtest"
)

func TestSyncNeverGivesAnUploadedStudyToTheDefaultTenantOrTheUploadingTenant(t *testing.T) {
	cases := []struct {
		name          string
		defaultTenant string
		evidence      []string
		uploaded      bool
		wantOwners    []string
		wantSkipped   int
	}{
		{name: "upload, default tenant set", defaultTenant: "tenant-a", uploaded: true, wantSkipped: 1},
		{name: "upload, the uploading tenant's own model run", defaultTenant: "tenant-a", evidence: []string{"tenant-a"}, uploaded: true, wantSkipped: 1},
		{name: "upload, another tenant's PACS lists the study", defaultTenant: "tenant-a", evidence: []string{"tenant-a", "tenant-b"}, uploaded: true, wantOwners: []string{"tenant-b"}},
		{name: "upload, multi-tenant install", uploaded: true, wantSkipped: 1},
		{name: "no upload, default tenant set", defaultTenant: "tenant-a", wantOwners: []string{"tenant-a"}},
		{name: "no upload, ingestion records", defaultTenant: "tenant-a", evidence: []string{"tenant-b"}, wantOwners: []string{"tenant-b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const study = "1.2.826.0.1.3680043.10.543.90"
			orthanc := &fakeOrthanc{}
			orthanc.add("orthanc-upload", study)
			server := httptest.NewServer(orthanc)
			defer server.Close()

			store := newSyncStore()
			if tc.evidence != nil {
				store.evidence[study] = tc.evidence
			}
			uploads := &uploadtest.Memory{}
			if tc.uploaded {
				uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: study, UploadedByUserID: "uploader", InstanceCount: 1})
			}
			sync := &TenantStudySync{Store: store, Uploads: uploads, OrthancBaseURL: server.URL, DefaultTenantID: tc.defaultTenant}

			for _, run := range []func() (TenantStudySyncReport, error){
				func() (TenantStudySyncReport, error) { return sync.Backfill(context.Background()) },
				func() (TenantStudySyncReport, error) {
					_, report, err := sync.Follow(context.Background(), 0)
					return report, err
				},
			} {
				report, err := run()
				require.NoError(t, err)
				if len(tc.wantOwners) == 0 {
					require.Equal(t, tc.wantSkipped, report.Uploads)
				}
				require.ElementsMatch(t, tc.wantOwners, store.ownersOf(study))
			}
		})
	}
}

// retentionOrthanc serves POST /instances, /tools/find, /tools/count-resources, /tools/bulk-delete and
// /tools/bulk-modify like Orthanc 1.12.5.
type retentionOrthanc struct {
	mu        sync.Mutex
	instances []heldInstance
	deleted   []string
	modified  []map[string]interface{}
	limit     int // LimitFindInstances
}

type heldInstance struct {
	id, study, sop string
	fromPACS       bool // a C-STORE; otherwise POST /instances
	modifiedFrom   string
}

// holding returns an Orthanc with instances prefix-1 to prefix-count of the study.
func holding(study, prefix string, count int, fromPACS bool) *retentionOrthanc {
	orthanc := &retentionOrthanc{}
	orthanc.store(study, prefix, count, fromPACS)
	return orthanc
}

func (orthanc *retentionOrthanc) store(study, prefix string, count int, fromPACS bool) {
	orthanc.mu.Lock()
	defer orthanc.mu.Unlock()
	for index := range count {
		id := fmt.Sprintf("%s-%d", prefix, index+1)
		orthanc.instances = append(orthanc.instances, heldInstance{id: id, study: study, sop: id, fromPACS: fromPACS})
	}
}

func (orthanc *retentionOrthanc) ids() []string {
	orthanc.mu.Lock()
	defer orthanc.mu.Unlock()
	ids := []string{}
	for _, instance := range orthanc.instances {
		ids = append(ids, instance.id)
	}
	return ids
}

func (orthanc *retentionOrthanc) remove(ids []string) {
	orthanc.instances = slices.DeleteFunc(orthanc.instances, func(instance heldInstance) bool { return slices.Contains(ids, instance.id) })
}

func (orthanc *retentionOrthanc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	orthanc.mu.Lock()
	defer orthanc.mu.Unlock()
	content, _ := io.ReadAll(r.Body)
	if study, ok := strings.CutPrefix(r.URL.Path, "/studies/"); ok {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"MainDicomTags": map[string]string{"StudyInstanceUID": study}})
		return
	}
	if r.URL.Path == "/instances" {
		uids, err := dicomUtils.ReadPart10UIDs(bytes.NewReader(content))
		if err != nil {
			http.Error(w, "bad file format", http.StatusBadRequest)
			return
		}
		status := "AlreadyStored"
		if !slices.ContainsFunc(orthanc.instances, func(held heldInstance) bool { return held.id == uids.SOPInstanceUID }) {
			status = "Success"
			orthanc.instances = append(orthanc.instances, heldInstance{id: uids.SOPInstanceUID, study: uids.StudyInstanceUID, sop: uids.SOPInstanceUID})
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"ID": uids.SOPInstanceUID, "ParentStudy": uids.StudyInstanceUID, "Status": status})
		return
	}
	var body struct {
		Query     map[string]string
		Resources []string
	}
	_ = json.Unmarshal(content, &body)
	switch r.URL.Path {
	case "/tools/count-resources":
		count := 0
		for _, instance := range orthanc.instances {
			if instance.study == body.Query["StudyInstanceUID"] {
				count++
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]int{"Count": count})
	case "/tools/find":
		found := []map[string]interface{}{}
		for _, instance := range orthanc.instances {
			if instance.study != body.Query["StudyInstanceUID"] || (body.Query["SOPInstanceUID"] != "" && instance.sop != body.Query["SOPInstanceUID"]) {
				continue
			}
			if orthanc.limit > 0 && len(found) == orthanc.limit {
				break
			}
			metadata := map[string]string{"Origin": "RestApi"}
			if instance.fromPACS {
				metadata["Origin"] = "DicomProtocol"
			}
			if instance.modifiedFrom != "" {
				metadata["Origin"], metadata["ModifiedFrom"] = "RestApi", instance.modifiedFrom
			}
			found = append(found, map[string]interface{}{"ID": instance.id, "ParentSeries": "series", "Metadata": metadata,
				"MainDicomTags": map[string]string{"SOPInstanceUID": instance.sop}})
		}
		_ = json.NewEncoder(w).Encode(found)
	case "/tools/bulk-delete":
		orthanc.remove(body.Resources)
		orthanc.deleted = append(orthanc.deleted, body.Resources...)
	case "/tools/bulk-modify":
		var request map[string]interface{}
		_ = json.Unmarshal(content, &request)
		orthanc.modified = append(orthanc.modified, request)
		for _, instance := range slices.Clone(orthanc.instances) {
			if slices.Contains(body.Resources, instance.id) {
				orthanc.instances = append(orthanc.instances, heldInstance{id: instance.id + "'", study: instance.study, sop: instance.id + "'", modifiedFrom: instance.id})
			}
		}
		orthanc.remove(body.Resources)
	default:
		http.NotFound(w, r)
	}
}

type auditSink struct {
	mu     sync.Mutex
	events []UploadAuditEvent
}

func (sink *auditSink) LogUpload(_ context.Context, event UploadAuditEvent) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.events = append(sink.events, event)
}

func TestRetentionDeletesExpiredUploadsOnlyAndNeverATenantsStudy(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	const (
		expiredUID   = "1.2.826.0.1.3680043.10.543.91"
		freshUID     = "1.2.826.0.1.3680043.10.543.92"
		retrievedUID = "1.2.826.0.1.3680043.10.543.93"
		grownUID     = "1.2.826.0.1.3680043.10.543.94"
		goneUID      = "1.2.826.0.1.3680043.10.543.95"
	)
	cases := []struct {
		name        string
		upload      entity.StudyUpload
		stowed      int
		pushed      int // by a PACS
		ownedBy     string
		wantDeleted bool
		wantClosed  bool
		wantEvent   string
	}{
		{
			name:   "expired upload is deleted",
			upload: entity.StudyUpload{ID: "expired", StudyInstanceUID: expiredUID, ExpiresAt: now.Add(-time.Minute), InstanceCount: 3},
			stowed: 3, wantDeleted: true, wantClosed: true, wantEvent: UploadEventExpiredDeleted,
		},
		{
			name:   "upload not expired yet is left alone",
			upload: entity.StudyUpload{ID: "fresh", StudyInstanceUID: freshUID, ExpiresAt: now.Add(time.Hour), InstanceCount: 2},
			stowed: 2,
		},
		{
			name:   "study a tenant retrieved is kept",
			upload: entity.StudyUpload{ID: "retrieved", StudyInstanceUID: retrievedUID, ExpiresAt: now.Add(-time.Hour), InstanceCount: 1},
			stowed: 1, pushed: 3, ownedBy: "tenant-b", wantClosed: true, wantEvent: UploadEventExpiredKept,
		},
		{
			name:   "study holding instances the upload did not store is kept, without the upload's",
			upload: entity.StudyUpload{ID: "grown", StudyInstanceUID: grownUID, ExpiresAt: now.Add(-time.Hour), InstanceCount: 1},
			stowed: 1, pushed: 4, wantDeleted: true, wantClosed: true, wantEvent: UploadEventExpiredKept,
		},
		{
			name:       "study already gone is closed",
			upload:     entity.StudyUpload{ID: "gone", StudyInstanceUID: goneUID, ExpiresAt: now.Add(-time.Hour), InstanceCount: 1},
			wantClosed: true, wantEvent: UploadEventExpiredMissing,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orthanc := holding(tc.upload.StudyInstanceUID, "stowed", tc.stowed, false)
			orthanc.store(tc.upload.StudyInstanceUID, "pushed", tc.pushed, true)
			server := httptest.NewServer(orthanc)
			defer server.Close()

			owners := newSyncStore()
			if tc.ownedBy != "" {
				require.NoError(t, owners.InsertTenantStudy(context.Background(), tc.ownedBy, tc.upload.StudyInstanceUID))
			}
			uploads := &uploadtest.Memory{}
			upload := tc.upload
			upload.TenantID, upload.UploadedByUserID = "tenant-a", "uploader"
			uploads.Add(upload)
			audit := &auditSink{}
			job := &UploadRetention{Uploads: uploads, Owners: owners, OrthancBaseURL: server.URL, Audit: audit, Now: func() time.Time { return now }, BatchSize: 1}

			report, err := job.RunOnce(context.Background())
			require.NoError(t, err)
			require.Zero(t, report.Failed)
			if tc.wantDeleted {
				require.Len(t, orthanc.deleted, tc.stowed)
				require.Len(t, orthanc.ids(), tc.pushed, "only the upload's instances are deleted")
			} else {
				require.Empty(t, orthanc.deleted, "the study stays in Orthanc")
			}
			require.Equal(t, tc.wantClosed, uploads.Get(upload.ID).DeletedAt != nil)
			if tc.wantEvent == "" {
				require.Empty(t, audit.events)
				return
			}
			require.Len(t, audit.events, 1)
			event := audit.events[0]
			require.Equal(t, tc.wantEvent, event.Event)
			require.Equal(t, upload.ID, event.UploadID)
			require.Equal(t, StudyUIDHash(upload.StudyInstanceUID), event.StudyHash)
			encoded, _ := json.Marshal(event)
			require.NotContains(t, string(encoded), upload.StudyInstanceUID, "audit entries carry no study UID")

			// a second pass finds nothing left to do
			report, err = job.RunOnce(context.Background())
			require.NoError(t, err)
			require.Zero(t, report.Expired)
		})
	}
}

func TestRetentionClosesEmptyUploadsAfterAnHour(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	const study = "1.2.826.0.1.3680043.10.543.96"
	cases := []struct {
		name      string
		started   time.Duration
		count     int
		receiving bool
		stowed    int // in Orthanc
		pushed    int // by a PACS
		wantOpen  bool
		wantCount int
		wantEvent string
	}{
		{name: "empty for two hours, not in Orthanc: closed", started: 2 * time.Hour, wantEvent: UploadEventAbandoned},
		{name: "empty for half an hour: left alone", started: 30 * time.Minute, wantOpen: true},
		{name: "count lost, instances in Orthanc: repaired", started: 2 * time.Hour, receiving: true, stowed: 4, wantOpen: true, wantCount: 4},
		{name: "empty for two hours, images from a PACS in Orthanc: closed", started: 2 * time.Hour, pushed: 4, wantEvent: UploadEventAbandoned},
		{name: "upload that stored instances: left alone", started: 2 * time.Hour, count: 2, stowed: 2, wantOpen: true, wantCount: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orthanc := holding(study, "stowed", tc.stowed, false)
			orthanc.store(study, "pushed", tc.pushed, true)
			server := httptest.NewServer(orthanc)
			defer server.Close()
			uploads := &uploadtest.Memory{}
			upload := entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: study, UploadedByUserID: "uploader",
				UploadedAt: now.Add(-tc.started), ExpiresAt: now.Add(29 * 24 * time.Hour), InstanceCount: tc.count}
			if tc.receiving {
				upload.Status = entity.UploadReceiving
			}
			uploads.Add(upload)
			audit := &auditSink{}
			job := &UploadRetention{Uploads: uploads, Owners: newSyncStore(), OrthancBaseURL: server.URL, Audit: audit, Now: func() time.Time { return now }}

			_, err := job.RunOnce(context.Background())
			require.NoError(t, err)
			row := uploads.Get("u1")
			require.Equal(t, tc.wantOpen, row.DeletedAt == nil)
			require.Equal(t, tc.wantCount, row.InstanceCount)
			require.Empty(t, orthanc.deleted, "nothing is deleted from Orthanc")
			if tc.wantEvent == "" {
				require.Empty(t, audit.events)
			} else {
				require.Len(t, audit.events, 1)
				require.Equal(t, tc.wantEvent, audit.events[0].Event)
			}
		})
	}
}
