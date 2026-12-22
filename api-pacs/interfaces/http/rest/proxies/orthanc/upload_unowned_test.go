package orthanc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
)

// restOrthanc adds to pagedOrthanc the REST calls of the retention job and the
// ownership sync, a hook that runs once a STOW-RS request has reached Orthanc
// and before it stores anything, and a switch that breaks QIDO-RS.
type restOrthanc struct {
	*pagedOrthanc
	beforeStore func()
	afterStore  func() // once it is stored; no answer follows
	qidoDown    bool   // /tools/find too
	deleteDown  bool
	refuseWith  string // the answer of a 409, nothing is stored
	refuse      bool   // STOW-RS stores nothing and answers 400
}

func (store *restOrthanc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, "/dicom-web"):
		if r.Method == http.MethodGet && store.qidoDown {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if hook := store.beforeStore; r.Method == http.MethodPost && hook != nil {
			store.beforeStore = nil
			hook()
		}
		if r.Method == http.MethodPost && store.refuseWith != "" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(store.refuseWith))
			return
		}
		if r.Method == http.MethodPost && store.refuse {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"00081199":{"vr":"SQ"}}`))
			return
		}
		if hook := store.afterStore; r.Method == http.MethodPost && hook != nil {
			store.afterStore = nil
			store.pagedOrthanc.ServeHTTP(httptest.NewRecorder(), r)
			hook()
			http.Error(w, "gone", http.StatusInternalServerError)
			return
		}
		store.pagedOrthanc.ServeHTTP(w, r)
	case strings.HasPrefix(r.URL.Path, "/tools/"):
		if store.qidoDown {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if store.deleteDown && strings.HasSuffix(r.URL.Path, "delete") {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		store.sharedOrthanc.serveTools(w, r)
	case r.URL.Path == "/studies":
		studies := []map[string]interface{}{}
		for _, instance := range onePerStudy(store.match(nil, "", "", "")) {
			studies = append(studies, map[string]interface{}{"ID": instance.studyUID, "MainDicomTags": map[string]string{"StudyInstanceUID": instance.studyUID}})
		}
		_ = json.NewEncoder(w).Encode(studies)
	default:
		http.NotFound(w, r)
	}
}

type lifecycleWorkspace struct {
	*uploadWorkspace
	store *restOrthanc
	url   string
}

func newLifecycleWorkspace(t *testing.T) *lifecycleWorkspace {
	t.Helper()
	store := &restOrthanc{pagedOrthanc: &pagedOrthanc{sharedOrthanc: newSharedOrthanc()}}
	upstream := httptest.NewServer(store)
	t.Cleanup(upstream.Close)
	t.Setenv("ORTHANC_BASE_URL", upstream.URL)
	return &lifecycleWorkspace{
		uploadWorkspace: newUploadWorkspace(newOwners("tenant-a"), uploaderA, colleagueA, plainA, reviewerA, adminA),
		store:           store, url: upstream.URL,
	}
}

func (workspace *lifecycleWorkspace) retain(t *testing.T, at time.Time) orthancService.UploadRetentionReport {
	t.Helper()
	job := &orthancService.UploadRetention{Uploads: workspace.uploads, Owners: workspace.owners, OrthancBaseURL: workspace.url,
		Audit: workspace.audit, Now: func() time.Time { return at }}
	report, err := job.RunOnce(context.Background())
	require.NoError(t, err)
	return report
}

// requireNotTheTenants checks that the default tenant neither reads the study
// nor is given it by the ownership sync.
func (workspace *lifecycleWorkspace) requireNotTheTenants(t *testing.T, instance cachedInstance) {
	t.Helper()
	sync := &orthancService.TenantStudySync{Store: workspace.owners, Uploads: workspace.uploads, OrthancBaseURL: workspace.url, DefaultTenantID: "tenant-a"}
	_, err := sync.Backfill(context.Background())
	require.NoError(t, err)
	require.Empty(t, workspace.owners.ownersOf(instance.studyUID), "the sync gives the study to the default tenant")
	for _, target := range []string{
		"/proxy/orthanc/dicom-web/studies",
		"/proxy/orthanc/dicom-web/studies?StudyInstanceUID=" + url.QueryEscape(instance.studyUID),
		"/proxy/orthanc/dicom-web/studies/" + instance.studyUID + "/metadata",
	} {
		got := workspace.do(t, plainA, http.MethodGet, target, nil, "")
		require.NotContains(t, got.Body.String(), instance.studyUID, "a user of the default tenant reads the private study")
	}
}

// Harm 1: the first request stored nothing. Its uploader retries after an hour
// and the retention job runs while the retry is storing.
func TestARetryDuringTheRetentionPassStaysPrivate(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("801", "PATIENT-RETRY")
	_, _, err := workspace.uploads.ClaimUpload(context.Background(), entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: instance.studyUID,
		UploadedByUserID: uploaderA.userID, UploadedAt: uploadTestNow.Add(-2 * time.Hour), ExpiresAt: uploadTestNow.Add(24 * time.Hour)})
	require.NoError(t, err)

	workspace.store.beforeStore = func() { workspace.retain(t, uploadTestNow) }
	got := workspace.upload(t, uploaderA, instance, true)
	require.Equal(t, http.StatusOK, got.Code, got.Body.String())
	require.True(t, workspace.store.containsSOP(instance.sopUID))
	workspace.requireNotTheTenants(t, instance)

	// and it is still purged at its expiry
	workspace.retain(t, uploadTestNow.Add(25*time.Hour))
	require.False(t, workspace.store.containsSOP(instance.sopUID))
}

// Harm 1, at expiry: the retention job runs just after the upload expired,
// while a request accepted just before is storing.
func TestARequestInFlightAtTheExpiryStaysPrivate(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("802", "PATIENT-EXPIRY")
	expiry := uploadTestNow.Add(10 * time.Minute)
	_, _, err := workspace.uploads.ClaimUpload(context.Background(), entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: instance.studyUID,
		UploadedByUserID: uploaderA.userID, UploadedAt: uploadTestNow.Add(-time.Minute), ExpiresAt: expiry})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, instance, true).Code)

	second := instance
	second.sopUID = instance.studyUID + ".1.2"
	workspace.store.beforeStore = func() { workspace.retain(t, expiry.Add(time.Minute)) }
	workspace.upload(t, uploaderA, second, true)
	workspace.requireNotTheTenants(t, second)

	workspace.retain(t, expiry.Add(2*time.Hour))
	require.False(t, workspace.store.containsSOP(instance.sopUID), "purged once the request ended")
	require.False(t, workspace.store.containsSOP(second.sopUID), "purged once the request ended")
}

// Harm 2: the count after the second request fails, so the recorded count is
// lower than what the upload stored when it expires.
func TestAnUploadWhoseCountFailedIsPurgedNotKept(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("803", "PATIENT-COUNT")
	require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, instance, true).Code)
	second := instance
	second.sopUID = instance.studyUID + ".1.2"
	workspace.store.beforeStore = func() { workspace.store.qidoDown = true }
	require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, second, true).Code)
	workspace.store.qidoDown = false
	require.True(t, workspace.store.containsSOP(second.sopUID))

	workspace.retain(t, uploadTestNow.Add(entity.UploadRetention()+time.Minute))
	workspace.requireNotTheTenants(t, instance)
	require.False(t, workspace.store.containsSOP(instance.sopUID), "the expired upload is deleted")
}
