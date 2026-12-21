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

// changeStage is an upload of study with recorded instances, Orthanc holding
// stored of them, and onModify in place of Orthanc's answer to /modify.
func changeStage(t *testing.T, row entity.StudyUpload, stored int, onModify http.HandlerFunc) (*uploadtest.Memory, *UploadModality, *int) {
	t.Helper()
	modified := 0
	orthanc := &retentionOrthanc{studies: map[string]string{"o-1": row.StudyInstanceUID}, instances: map[string]int{"o-1": stored}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/modify") {
			modified++
			if onModify != nil {
				onModify(w, r)
			}
			return
		}
		orthanc.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	uploads := &uploadtest.Memory{}
	row.ID, row.TenantID, row.UploadedByUserID, row.ExpiresAt = "u1", "tenant-a", "uploader", time.Now().Add(time.Hour)
	uploads.Add(row)
	return uploads, &UploadModality{Uploads: uploads, Owners: newSyncStore(), OrthancBaseURL: server.URL}, &modified
}

// Images that came from a PACS for an upload that stored none are neither
// rewritten nor adopted; an upload still receiving is not known well enough.
func TestChangeModalityLeavesImagesTheUploadDidNotStore(t *testing.T) {
	lease := time.Now().Add(time.Hour)
	for name, row := range map[string]entity.StudyUpload{
		"claimed":   {StudyInstanceUID: "1.2.30.1"},
		"receiving": {StudyInstanceUID: "1.2.30.1", Status: entity.UploadReceiving, LeaseUntil: &lease},
	} {
		uploads, changer, modified := changeStage(t, row, 50, nil)
		before := uploads.Get("u1")
		err := changer.ChangeModality(context.Background(), "tenant-a", "uploader", false, "1.2.30.1", "US")
		require.ErrorIs(t, err, ErrUploadNotChangeable, name)
		require.Zero(t, *modified, name)
		require.Equal(t, before, uploads.Get("u1"), name)
	}
}

// However the change ends, the upload is not left with an open request.
func TestChangeModalityEndsItsRequest(t *testing.T) {
	const study = "1.2.30.2"
	row := entity.StudyUpload{StudyInstanceUID: study, InstanceCount: 2}
	for _, tc := range []struct {
		name       string
		modify     http.HandlerFunc
		wantStatus entity.UploadStatus
	}{
		{"Orthanc refuses", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusInternalServerError) }, entity.UploadLive},
		{"Orthanc does not answer", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, entity.UploadReceiving},
	} {
		uploads, changer, _ := changeStage(t, row, 2, tc.modify)
		require.Error(t, changer.ChangeModality(context.Background(), "tenant-a", "uploader", false, study, "US"), tc.name)
		require.Equal(t, tc.wantStatus, uploads.Get("u1").Status, tc.name)
		require.Zero(t, uploads.Get("u1").OpenRequests, tc.name)
	}

	uploads, changer, _ := changeStage(t, row, 2, nil)
	changer.Client = &http.Client{Transport: panicOnModify{}}
	require.PanicsWithValue(t, "bug", func() {
		_ = changer.ChangeModality(context.Background(), "tenant-a", "uploader", false, study, "US")
	})
	require.Zero(t, uploads.Get("u1").OpenRequests)

	// the upload was closed under the change
	uploads, changer, _ = changeStage(t, row, 2, func(http.ResponseWriter, *http.Request) {
		_, err := uploads.TransitionUpload(context.Background(), entity.SettleIdleUpload(uploads.Get("u1"), 2, time.Now().Add(2*time.Hour)))
		require.NoError(t, err)
		purging, err := uploads.TransitionUpload(context.Background(), entity.PurgeUpload("u1", time.Now().Add(2*time.Hour)))
		require.NoError(t, err)
		_, err = uploads.TransitionUpload(context.Background(), entity.FinishPurge(purging, entity.UploadClosedDeleted, time.Now().Add(2*time.Hour)))
		require.NoError(t, err)
	})
	require.ErrorIs(t, changer.ChangeModality(context.Background(), "tenant-a", "uploader", false, study, "US"), ErrUploadNotFound)
}

type panicOnModify struct{}

func (panicOnModify) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/modify") {
		panic("bug")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A request that ends after its lease must not take a later request off the
// open ones, which would settle the upload while that one is storing.
func TestAStaleRequestDoesNotEndALaterOne(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	uploads := &uploadtest.Memory{}
	uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: "1.2.30.3", UploadedByUserID: "uploader", ExpiresAt: start.Add(240 * time.Hour)})
	stale, err := uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", start))
	require.NoError(t, err)
	later := start.Add(2 * time.Hour)
	_, err = uploads.TransitionUpload(ctx, entity.SettleIdleUpload(uploads.Get("u1"), 1, later))
	require.NoError(t, err)
	current, err := uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", later))
	require.NoError(t, err)

	requests := &UploadRequests{Uploads: uploads, Owners: newSyncStore(), Now: func() time.Time { return later }}
	stored := 1
	count := func(context.Context) (int, error) { return stored, nil }
	_, err = requests.End(ctx, stale, true, count)
	require.NoError(t, err)
	require.Equal(t, entity.UploadReceiving, uploads.Get("u1").Status)
	require.Equal(t, 1, uploads.Get("u1").OpenRequests, "the later request is still open")
	stored = 3
	_, err = requests.End(ctx, current, true, count)
	require.NoError(t, err)
	require.Equal(t, entity.UploadLive, uploads.Get("u1").Status)
	require.Equal(t, 3, uploads.Get("u1").InstanceCount)
}

// Late instances when the study is already someone's again.
func TestLateInstancesOfAStudyUploadedAgain(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	closed := now.Add(-time.Minute)
	for _, tc := range []struct {
		name, again string
		wantCount   int
	}{
		{"by the same user: counted in their new upload", "uploader", 4},
		{"by another user: not counted, so not shown to them", "other", 1},
	} {
		uploads := &uploadtest.Memory{}
		uploads.Add(entity.StudyUpload{ID: "old", TenantID: "tenant-a", StudyInstanceUID: "1.2.30.4", UploadedByUserID: "uploader",
			Status: entity.UploadClosed, ClosedReason: entity.UploadClosedAbandoned, DeletedAt: &closed, ExpiresAt: now})
		uploads.Add(entity.StudyUpload{ID: "new", TenantID: "tenant-a", StudyInstanceUID: "1.2.30.4", UploadedByUserID: tc.again,
			InstanceCount: 1, UploadedAt: now, ExpiresAt: now.Add(time.Hour)})
		requests := &UploadRequests{Uploads: uploads, Owners: newSyncStore(), Now: func() time.Time { return now }}
		_, err := requests.End(ctx, uploads.Get("old"), true, func(context.Context) (int, error) { return 4, nil })
		require.ErrorIs(t, err, ErrUploadRefused, tc.name)
		require.Equal(t, entity.UploadLive, uploads.Get("new").Status, tc.name)
		require.Equal(t, tc.wantCount, uploads.Get("new").InstanceCount, tc.name)
	}
}
