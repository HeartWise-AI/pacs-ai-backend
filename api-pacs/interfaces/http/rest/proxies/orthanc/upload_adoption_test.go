package orthanc

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
)

func (workspace *lifecycleWorkspace) push(instances ...cachedInstance) {
	workspace.store.sharedOrthanc.mu.Lock()
	defer workspace.store.sharedOrthanc.mu.Unlock()
	workspace.store.instances = append(workspace.store.instances, instances...)
}

// requireNobodyReads checks that no user of the workspace, the uploader and
// uploads.view_all included, finds or opens the study.
func (workspace *lifecycleWorkspace) requireNobodyReads(t *testing.T, instance cachedInstance) {
	t.Helper()
	workspace.requireNobodyOpens(t, instance)
	for _, user := range []workspaceUser{uploaderA, reviewerA, adminA, colleagueA, plainA} {
		for _, target := range []string{"/v1/uploads", "/proxy/orthanc/dicom-web/studies"} {
			require.NotContains(t, workspace.do(t, user, http.MethodGet, target, nil, "").Body.String(), instance.studyUID, "%s finds it in %s", user.userID, target)
		}
	}
}

func (workspace *lifecycleWorkspace) requireNobodyOpens(t *testing.T, instance cachedInstance) {
	t.Helper()
	for _, user := range []workspaceUser{uploaderA, reviewerA, adminA, colleagueA, plainA} {
		got := workspace.do(t, user, http.MethodGet, "/proxy/orthanc/dicom-web/studies/"+instance.studyUID+"/metadata", nil, "")
		require.Equal(t, http.StatusNotFound, got.Code, user.userID)
	}
}

func series(instance cachedInstance, from, count int) []cachedInstance {
	var out []cachedInstance
	for index := range count {
		one := instance
		one.sopUID = fmt.Sprintf("%s.7.%d", instance.studyUID, from+index)
		out = append(out, one)
	}
	return out
}

// An upload that stored images, and may have AI results, whose images are gone
// from Orthanc: a request that stores nothing must not turn it into an empty,
// abandoned upload that a colleague takes over with its results.
func TestAnUploadThatStoredImagesIsNeverAbandoned(t *testing.T) {
	for index, answered := range []bool{true, false} {
		t.Run(fmt.Sprintf("answered %t", answered), func(t *testing.T) {
			workspace := newLifecycleWorkspace(t)
			instance := tenantInstance(fmt.Sprintf("83%d", index), "PATIENT-GONE")
			workspace.uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: instance.studyUID, UploadedByUserID: uploaderA.userID,
				UploadedAt: uploadTestNow.Add(-3 * time.Hour), ExpiresAt: uploadTestNow.Add(240 * time.Hour), InstanceCount: 5})
			at := uploadTestNow
			if answered {
				workspace.store.refuse = true
			} else {
				workspace.store.beforeStore = func() { panic(http.ErrAbortHandler) }
				at = at.Add(entity.UploadReceivingLease)
			}
			workspace.upload(t, uploaderA, instance, true)
			workspace.store.refuse = false
			workspace.retain(t, at)

			require.Equal(t, http.StatusConflict, workspace.upload(t, colleagueA, instance, true).Code, "a colleague takes the study and its results")
			row := workspace.uploads.Get("u1")
			require.Equal(t, entity.UploadLive, row.Status)
			require.Equal(t, 5, row.InstanceCount)
			require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, instance, true).Code, "its uploader still recovers it")
		})
	}
}

// Images of the same study that reached Orthanc some other way (a PACS push)
// never become part of an upload.
func TestAnUploadDoesNotAdoptImagesItDidNotStore(t *testing.T) {
	for index, tc := range []struct {
		name     string
		recorded int
		act      func(*testing.T, *lifecycleWorkspace, cachedInstance)
	}{
		{name: "empty upload, retention", act: func(t *testing.T, workspace *lifecycleWorkspace, _ cachedInstance) {
			workspace.retain(t, uploadTestNow.Add(2*time.Hour))
		}},
		{name: "empty upload, its uploader continues", act: func(t *testing.T, workspace *lifecycleWorkspace, instance cachedInstance) {
			require.Equal(t, http.StatusConflict, workspace.upload(t, uploaderA, instance, true).Code)
		}},
		{name: "live upload, its uploader continues", recorded: 1, act: func(t *testing.T, workspace *lifecycleWorkspace, instance cachedInstance) {
			require.Equal(t, http.StatusConflict, workspace.upload(t, uploaderA, instance, true).Code)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := newLifecycleWorkspace(t)
			instance := tenantInstance(fmt.Sprintf("84%d", index), "PATIENT-PUSHED")
			workspace.uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: instance.studyUID, UploadedByUserID: uploaderA.userID,
				UploadedAt: uploadTestNow.Add(-30 * time.Minute), ExpiresAt: uploadTestNow.Add(24 * time.Hour), InstanceCount: tc.recorded})
			if tc.recorded > 0 { // stored before instances were recorded
				own := instance
				own.sopUID, own.origin = instance.studyUID+".1.9", "Plugins"
				workspace.push(own)
			}
			workspace.push(series(instance, 0, 4)...)
			tc.act(t, workspace, instance)
			workspace.requireNobodyOpens(t, instance)
			workspace.requireNotTheTenants(t, instance)
			require.Equal(t, tc.recorded, workspace.uploads.Get("u1").InstanceCount)
			workspace.retain(t, uploadTestNow.Add(25*time.Hour))
			require.Len(t, workspace.store.match(nil, instance.studyUID, "", ""), 4, "the pushed study is not deleted")
		})
	}
}

// Orthanc did not answer a first request and is still storing it when the
// uploader's next request ends normally.
func TestAnAnsweredRequestDoesNotSettleAnUnansweredOne(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("850", "PATIENT-TWO")
	workspace.store.beforeStore = func() { panic(http.ErrAbortHandler) }
	require.Equal(t, http.StatusBadGateway, workspace.upload(t, uploaderA, instance, true).Code)
	require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, instance, true).Code)
	require.Equal(t, entity.UploadReceiving, workspace.lifetimes(t, instance.studyUID)[0].Status)

	first := series(instance, 0, 3) // the first request's images
	for index := range first {
		first[index].origin = "Plugins"
	}
	workspace.push(first...)
	workspace.retain(t, uploadTestNow.Add(entity.UploadReceivingLease))
	upload := workspace.lifetimes(t, instance.studyUID)[0]
	require.Equal(t, entity.UploadLive, upload.Status)
	require.Equal(t, 4, upload.InstanceCount)
	require.Contains(t, workspace.do(t, uploaderA, http.MethodGet, "/proxy/orthanc/dicom-web/studies", nil, "").Body.String(), instance.studyUID)
	workspace.requireNotTheTenants(t, instance)

	workspace.retain(t, upload.ExpiresAt)
	require.Empty(t, workspace.store.match(nil, instance.studyUID, "", ""), "purged at its expiry")
}

// Instances land after their upload ended, however it ended. Nobody reads
// them, and they are deleted.
func TestLateInstancesAreReadByNobodyAndPurged(t *testing.T) {
	ctx := context.Background()
	lapse := uploadTestNow.Add(entity.UploadReceivingLease)
	for index, ended := range []string{"abandoned", "deleted", "purging"} {
		t.Run(ended, func(t *testing.T) {
			workspace := newLifecycleWorkspace(t)
			instance := tenantInstance(fmt.Sprintf("86%d", index), "PATIENT-LATE")
			workspace.uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: instance.studyUID, UploadedByUserID: uploaderA.userID,
				UploadedAt: uploadTestNow.Add(-3 * time.Hour), ExpiresAt: uploadTestNow.Add(time.Minute)})
			workspace.store.beforeStore = func() {
				if ended == "abandoned" {
					_, err := workspace.uploads.TransitionUpload(ctx, entity.AbandonUpload("u1", lapse))
					require.NoError(t, err)
					return
				}
				_, err := workspace.uploads.TransitionUpload(ctx, entity.SettleIdleUpload(workspace.uploads.Get("u1"), []string{"earlier"}, nil, lapse))
				require.NoError(t, err)
				_, err = workspace.uploads.TransitionUpload(ctx, entity.PurgeUpload("u1", lapse))
				require.NoError(t, err)
				if ended == "deleted" {
					_, err := workspace.uploads.TransitionUpload(ctx, entity.FinishPurge("u1", entity.UploadClosedDeleted, lapse))
					require.NoError(t, err)
				}
			}
			require.Equal(t, http.StatusConflict, workspace.upload(t, uploaderA, instance, true).Code)
			require.False(t, workspace.store.containsSOP(instance.sopUID), "it landed and is deleted at once")
			workspace.requireNobodyReads(t, instance)
			workspace.requireNotTheTenants(t, instance)
			workspace.retain(t, lapse.Add(entity.UploadSweepInterval))
			require.False(t, workspace.store.containsSOP(instance.sopUID))
			workspace.requireNotTheTenants(t, instance)
		})
	}
}

// A request lands while the purge of its upload has already looked Orthanc
// over and is about to close the upload.
func TestInstancesLandingAtTheEndOfAPurgeAreStillPurged(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("870", "PATIENT-RACE")
	workspace.uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: instance.studyUID, UploadedByUserID: uploaderA.userID,
		UploadedAt: uploadTestNow.Add(-3 * time.Hour), ExpiresAt: uploadTestNow.Add(time.Minute), InstanceCount: 1})
	lapse := uploadTestNow.Add(entity.UploadReceivingLease)
	inFlight, land, landed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	workspace.store.beforeStore = func() { close(inFlight); <-land }
	go func() { defer close(landed); workspace.upload(t, uploaderA, instance, true) }()
	<-inFlight
	workspace.uploads.BeforeTransition = func(change entity.UploadTransition) {
		if change.To == entity.UploadClosed { // the purge found nothing left
			workspace.uploads.BeforeTransition = nil
			close(land)
			<-landed
		}
	}
	workspace.retain(t, lapse)
	require.False(t, workspace.store.containsSOP(instance.sopUID), "deleted by the request itself")
	workspace.requireNobodyReads(t, instance)
	workspace.requireNotTheTenants(t, instance)
}

type panickingTransport struct{ http.RoundTripper }

func (transport panickingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost {
		panic("bug")
	}
	return transport.RoundTripper.RoundTrip(r)
}

// A request that ends in a panic does not keep the upload open.
func TestAPanickingRequestIsEnded(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("880", "PATIENT-PANIC")
	original := http.DefaultTransport
	http.DefaultTransport = panickingTransport{original}
	defer func() { http.DefaultTransport = original }()
	require.PanicsWithValue(t, "bug", func() { workspace.upload(t, uploaderA, instance, true) })
	upload := workspace.lifetimes(t, instance.studyUID)[0]
	require.Equal(t, entity.UploadReceiving, upload.Status, "Orthanc may still be storing")
	require.Zero(t, upload.OpenRequests)
}
