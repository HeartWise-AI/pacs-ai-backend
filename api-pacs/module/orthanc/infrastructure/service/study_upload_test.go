package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// uploadRows is an in-memory tenant_study_uploads.
type uploadRows struct {
	mu   sync.Mutex
	rows []*entity.StudyUpload
}

func (store *uploadRows) add(upload entity.StudyUpload) {
	store.mu.Lock()
	defer store.mu.Unlock()
	row := upload
	store.rows = append(store.rows, &row)
}

func (store *uploadRows) get(id string) entity.StudyUpload {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, row := range store.rows {
		if row.ID == id {
			return *row
		}
	}
	return entity.StudyUpload{}
}

func (store *uploadRows) SelectLiveUploads(_ context.Context, studies []string) ([]entity.StudyUpload, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := []entity.StudyUpload{}
	for _, row := range store.rows {
		for _, study := range studies {
			if row.StudyInstanceUID == study && row.DeletedAt == nil {
				out = append(out, *row)
			}
		}
	}
	return out, nil
}

func (store *uploadRows) ClaimUpload(context.Context, entity.StudyUpload) (entity.StudyUpload, bool, error) {
	panic("not used")
}

func (store *uploadRows) UpdateInstanceCount(context.Context, string, int) error { panic("not used") }

func (store *uploadRows) ListUploads(context.Context, string, string) ([]entity.StudyUpload, error) {
	panic("not used")
}

func (store *uploadRows) HasLiveUploadsHiddenFrom(context.Context, string, string, bool) (bool, error) {
	panic("not used")
}

func (store *uploadRows) SelectExpiredUploads(_ context.Context, now time.Time, limit int) ([]entity.StudyUpload, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := []entity.StudyUpload{}
	for _, row := range store.rows {
		if row.DeletedAt == nil && !row.ExpiresAt.After(now) && len(out) < limit {
			out = append(out, *row)
		}
	}
	return out, nil
}

func (store *uploadRows) SelectAbandonedUploads(_ context.Context, startedBefore time.Time, limit int) ([]entity.StudyUpload, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := []entity.StudyUpload{}
	for _, row := range store.rows {
		if row.DeletedAt == nil && row.InstanceCount == 0 && !row.UploadedAt.After(startedBefore) && len(out) < limit {
			out = append(out, *row)
		}
	}
	return out, nil
}

func (store *uploadRows) MarkUploadDeleted(_ context.Context, id string, at time.Time) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, row := range store.rows {
		if row.ID == id && row.DeletedAt == nil {
			row.DeletedAt = &at
		}
	}
	return nil
}

var _ repository.OrthancStudyUploadRepositoryInterface = (*uploadRows)(nil)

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
			uploads := &uploadRows{}
			if tc.uploaded {
				uploads.add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: study, UploadedByUserID: "uploader", InstanceCount: 1})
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

// retentionOrthanc serves /tools/lookup, /studies/{id}/statistics and
// DELETE /studies/{id} like Orthanc's REST API.
type retentionOrthanc struct {
	mu        sync.Mutex
	studies   map[string]string // Orthanc ID -> Study Instance UID
	instances map[string]int    // Orthanc ID -> instances
	deleted   []string
}

func (orthanc *retentionOrthanc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	orthanc.mu.Lock()
	defer orthanc.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/tools/lookup":
		body, _ := io.ReadAll(r.Body)
		found := []map[string]string{}
		for id, uid := range orthanc.studies {
			if uid == strings.TrimSpace(string(body)) {
				found = append(found, map[string]string{"ID": id, "Type": "Study", "Path": "/studies/" + id})
			}
		}
		_ = json.NewEncoder(w).Encode(found)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/statistics"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/studies/"), "/statistics")
		if _, ok := orthanc.studies[id]; !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"CountInstances": orthanc.instances[id]})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/studies/"):
		id := strings.TrimPrefix(r.URL.Path, "/studies/")
		if _, ok := orthanc.studies[id]; !ok {
			http.NotFound(w, r)
			return
		}
		delete(orthanc.studies, id)
		orthanc.deleted = append(orthanc.deleted, id)
		_, _ = w.Write([]byte("{}"))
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
		orthancID   string
		instances   int
		ownedBy     string
		wantDeleted bool
		wantClosed  bool
		wantEvent   string
	}{
		{
			name:      "expired upload is deleted",
			upload:    entity.StudyUpload{ID: "expired", StudyInstanceUID: expiredUID, ExpiresAt: now.Add(-time.Minute), InstanceCount: 3},
			orthancID: "o-expired", instances: 3, wantDeleted: true, wantClosed: true, wantEvent: UploadEventExpiredDeleted,
		},
		{
			name:      "upload not expired yet is left alone",
			upload:    entity.StudyUpload{ID: "fresh", StudyInstanceUID: freshUID, ExpiresAt: now.Add(time.Hour), InstanceCount: 2},
			orthancID: "o-fresh", instances: 2,
		},
		{
			name:      "study a tenant retrieved is kept",
			upload:    entity.StudyUpload{ID: "retrieved", StudyInstanceUID: retrievedUID, ExpiresAt: now.Add(-time.Hour), InstanceCount: 1},
			orthancID: "o-retrieved", instances: 4, ownedBy: "tenant-b", wantClosed: true, wantEvent: UploadEventExpiredKept,
		},
		{
			name:      "study holding instances the upload did not store is kept",
			upload:    entity.StudyUpload{ID: "grown", StudyInstanceUID: grownUID, ExpiresAt: now.Add(-time.Hour), InstanceCount: 1},
			orthancID: "o-grown", instances: 5, wantClosed: true, wantEvent: UploadEventExpiredKept,
		},
		{
			name:       "study already gone is closed",
			upload:     entity.StudyUpload{ID: "gone", StudyInstanceUID: goneUID, ExpiresAt: now.Add(-time.Hour), InstanceCount: 1},
			wantClosed: true, wantEvent: UploadEventExpiredMissing,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orthanc := &retentionOrthanc{studies: map[string]string{}, instances: map[string]int{}}
			if tc.orthancID != "" {
				orthanc.studies[tc.orthancID] = tc.upload.StudyInstanceUID
				orthanc.instances[tc.orthancID] = tc.instances
			}
			server := httptest.NewServer(orthanc)
			defer server.Close()

			owners := newSyncStore()
			if tc.ownedBy != "" {
				require.NoError(t, owners.InsertTenantStudy(context.Background(), tc.ownedBy, tc.upload.StudyInstanceUID))
			}
			uploads := &uploadRows{}
			upload := tc.upload
			upload.TenantID, upload.UploadedByUserID = "tenant-a", "uploader"
			uploads.add(upload)
			audit := &auditSink{}
			job := &UploadRetention{Uploads: uploads, Owners: owners, OrthancBaseURL: server.URL, Audit: audit, Now: func() time.Time { return now }, BatchSize: 1}

			report, err := job.RunOnce(context.Background())
			require.NoError(t, err)
			require.Zero(t, report.Failed)
			if tc.wantDeleted {
				require.Equal(t, []string{tc.orthancID}, orthanc.deleted)
			} else {
				require.Empty(t, orthanc.deleted, "the study stays in Orthanc")
			}
			require.Equal(t, tc.wantClosed, uploads.get(upload.ID).DeletedAt != nil)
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
		instances int // in Orthanc
		wantOpen  bool
		wantCount int
		wantEvent string
	}{
		{name: "empty for two hours, not in Orthanc: closed", started: 2 * time.Hour, wantEvent: UploadEventAbandoned},
		{name: "empty for half an hour: left alone", started: 30 * time.Minute, wantOpen: true},
		{name: "count lost, instances in Orthanc: repaired", started: 2 * time.Hour, instances: 4, wantOpen: true, wantCount: 4},
		{name: "upload that stored instances: left alone", started: 2 * time.Hour, count: 2, instances: 2, wantOpen: true, wantCount: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orthanc := &retentionOrthanc{studies: map[string]string{}, instances: map[string]int{}}
			if tc.instances > 0 {
				orthanc.studies["o-study"] = study
				orthanc.instances["o-study"] = tc.instances
			}
			server := httptest.NewServer(orthanc)
			defer server.Close()
			uploads := &countingRows{uploadRows: &uploadRows{}}
			uploads.add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: study, UploadedByUserID: "uploader",
				UploadedAt: now.Add(-tc.started), ExpiresAt: now.Add(29 * 24 * time.Hour), InstanceCount: tc.count})
			audit := &auditSink{}
			job := &UploadRetention{Uploads: uploads, Owners: newSyncStore(), OrthancBaseURL: server.URL, Audit: audit, Now: func() time.Time { return now }}

			_, err := job.RunOnce(context.Background())
			require.NoError(t, err)
			row := uploads.get("u1")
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

// countingRows stores instance counts, which uploadRows does not.
type countingRows struct {
	*uploadRows
}

func (store *countingRows) UpdateInstanceCount(_ context.Context, id string, count int) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, row := range store.rows {
		if row.ID == id && row.DeletedAt == nil {
			row.InstanceCount = count
		}
	}
	return nil
}
