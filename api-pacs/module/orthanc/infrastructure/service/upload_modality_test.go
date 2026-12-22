package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
	"api-pacs/module/orthanc/domain/repository/uploadtest"
)

func TestChangeModalityOfAnUploadedStudy(t *testing.T) {
	const study = "1.2.826.0.1.3680043.10.543.97"
	cases := []struct {
		name         string
		userID       string
		viewAll      bool
		tenantID     string
		modality     string
		instances    int
		pushed       int // by a PACS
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
		{name: "study holding other instances", userID: "uploader", tenantID: "tenant-a", modality: "US", instances: 2, pushed: 1, wantErr: ErrUploadNotChangeable},
		{name: "study gone from Orthanc", userID: "uploader", tenantID: "tenant-a", modality: "US", wantErr: ErrUploadNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orthanc := holding(study, "o", tc.instances, false)
			orthanc.store(study, "pushed", tc.pushed, true)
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
			body := orthanc.modified[0]
			require.Equal(t, []interface{}{"o-1", "o-2"}, body["Resources"])
			require.Equal(t, strings.ToUpper(tc.modality), body["Replace"].(map[string]interface{})["Modality"])
			require.Regexp(t, `^2\.25\.[1-9][0-9]*$`, body["Replace"].(map[string]interface{})["SeriesInstanceUID"])
			row := uploads.Get("u-1")
			require.Equal(t, entity.UploadLive, row.Status)
			require.Equal(t, 2, row.InstanceCount)
			own, err := uploads.SelectUploadInstances(context.Background(), "u-1")
			require.NoError(t, err)
			require.Equal(t, []string{"o-1'", "o-2'"}, own, "the copies replace the originals")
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

// changeStage is an upload of row's study with row.InstanceCount instances, and
// onModify before Orthanc's modification (it returns false to answer itself).
func changeStage(t *testing.T, row entity.StudyUpload, onModify func(http.ResponseWriter, *retentionOrthanc) bool) (*uploadtest.Memory, *UploadModality, *retentionOrthanc) {
	t.Helper()
	orthanc := holding(row.StudyInstanceUID, "o", row.InstanceCount, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tools/bulk-modify" && onModify != nil && !onModify(w, orthanc) {
			return
		}
		orthanc.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	uploads := &uploadtest.Memory{}
	row.ID, row.TenantID, row.UploadedByUserID, row.ExpiresAt = "u1", "tenant-a", "uploader", time.Now().Add(time.Hour)
	uploads.Add(row)
	return uploads, &UploadModality{Uploads: uploads, Owners: newSyncStore(), OrthancBaseURL: server.URL}, orthanc
}

// Images that came from a PACS for an upload that stored none are neither
// rewritten nor adopted; an upload still receiving is not known well enough.
func TestChangeModalityLeavesImagesTheUploadDidNotStore(t *testing.T) {
	lease := time.Now().Add(time.Hour)
	for name, row := range map[string]entity.StudyUpload{
		"claimed":   {StudyInstanceUID: "1.2.30.1"},
		"receiving": {StudyInstanceUID: "1.2.30.1", Status: entity.UploadReceiving, LeaseUntil: &lease},
	} {
		uploads, changer, orthanc := changeStage(t, row, nil)
		orthanc.store(row.StudyInstanceUID, "pushed", 50, true)
		before := uploads.Get("u1")
		err := changer.ChangeModality(context.Background(), "tenant-a", "uploader", false, "1.2.30.1", "US")
		require.ErrorIs(t, err, ErrUploadNotChangeable, name)
		require.Empty(t, orthanc.modified, name)
		require.Equal(t, before, uploads.Get("u1"), name)
	}
}

// However the change ends, the upload is not left with an open request.
func TestChangeModalityEndsItsRequest(t *testing.T) {
	const study = "1.2.30.2"
	row := entity.StudyUpload{StudyInstanceUID: study, InstanceCount: 2}
	var uploads *uploadtest.Memory
	var changer *UploadModality
	for _, tc := range []struct {
		name       string
		modify     func(http.ResponseWriter, *retentionOrthanc) bool
		wantStatus entity.UploadStatus
	}{
		{"Orthanc refuses", func(w http.ResponseWriter, _ *retentionOrthanc) bool {
			http.Error(w, "no", http.StatusInternalServerError)
			return false
		}, entity.UploadLive},
		{"Orthanc does not answer", func(http.ResponseWriter, *retentionOrthanc) bool { panic(http.ErrAbortHandler) }, entity.UploadReceiving},
	} {
		uploads, changer, _ = changeStage(t, row, tc.modify)
		require.Error(t, changer.ChangeModality(context.Background(), "tenant-a", "uploader", false, study, "US"), tc.name)
		require.Equal(t, tc.wantStatus, uploads.Get("u1").Status, tc.name)
		require.Zero(t, uploads.Get("u1").OpenRequests, tc.name)
	}

	uploads, changer, _ = changeStage(t, row, nil)
	changer.Client = &http.Client{Transport: panicOnModify{}}
	require.PanicsWithValue(t, "bug", func() {
		_ = changer.ChangeModality(context.Background(), "tenant-a", "uploader", false, study, "US")
	})
	require.Zero(t, uploads.Get("u1").OpenRequests)

	// the upload was closed under the change
	uploads, changer, orthanc := changeStage(t, row, func(http.ResponseWriter, *retentionOrthanc) bool {
		_, err := uploads.TransitionUpload(context.Background(), entity.SettleIdleUpload(uploads.Get("u1"), nil, nil, time.Now().Add(2*time.Hour)))
		require.NoError(t, err)
		_, err = uploads.TransitionUpload(context.Background(), entity.PurgeUpload("u1", time.Now().Add(2*time.Hour)))
		require.NoError(t, err)
		_, err = uploads.TransitionUpload(context.Background(), entity.FinishPurge("u1", entity.UploadClosedDeleted, time.Now().Add(2*time.Hour)))
		require.NoError(t, err)
		return true
	})
	require.ErrorIs(t, changer.ChangeModality(context.Background(), "tenant-a", "uploader", false, study, "US"), ErrUploadNotFound)
	require.Len(t, orthanc.ids(), 2, "what the change stored is not deleted on a guess, the ended upload keeps it private")
}

type panicOnModify struct{}

func (panicOnModify) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/tools/bulk-modify" {
		panic("bug")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A PACS sends the study while the exam type of the upload changes: its images
// are neither modified, nor counted, nor deleted at the expiry.
func TestChangeModalityDoesNotAdoptAPush(t *testing.T) {
	const study = "1.2.30.5"
	uploads, changer, orthanc := changeStage(t, entity.StudyUpload{StudyInstanceUID: study, InstanceCount: 2}, func(_ http.ResponseWriter, orthanc *retentionOrthanc) bool {
		orthanc.store(study, "pushed", 50, true)
		return true
	})
	require.NoError(t, changer.ChangeModality(context.Background(), "tenant-a", "uploader", false, study, "US"))
	require.Equal(t, entity.UploadLive, uploads.Get("u1").Status)
	require.Equal(t, 2, uploads.Get("u1").InstanceCount)
	integrity := &UploadIntegrity{Uploads: func() repository.OrthancStudyUploadRepositoryInterface { return uploads }, OrthancBaseURL: func() string { return changer.OrthancBaseURL }}
	intact, err := integrity.Intact(context.Background(), uploads.Get("u1"))
	require.NoError(t, err)
	require.False(t, intact, "the uploader does not read the PACS images")
	job := &UploadRetention{Uploads: uploads, Owners: newSyncStore(), OrthancBaseURL: changer.OrthancBaseURL, Now: func() time.Time { return time.Now().Add(2 * time.Hour) }}
	_, err = job.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, entity.UploadClosedKept, uploads.Get("u1").ClosedReason)
	require.Len(t, orthanc.ids(), 50)
	require.ElementsMatch(t, []string{"o-1'", "o-2'"}, orthanc.deleted)
}
