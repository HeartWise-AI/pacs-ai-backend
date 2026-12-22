package orthanc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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

// Instances land after their upload ended, however it ended, which the limit of
// a request prevents. Nobody reads them.
func TestLateInstancesAreReadByNobody(t *testing.T) {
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
			workspace.requireNobodyReads(t, instance)
			workspace.requireNotTheTenants(t, instance)
			workspace.retain(t, lapse.Add(entity.UploadSweepInterval))
			workspace.requireNobodyReads(t, instance)
			workspace.requireNotTheTenants(t, instance)
		})
	}
}

// A request lands while the purge of its upload has already looked Orthanc
// over and is about to close the upload.
func TestInstancesLandingAtTheEndOfAPurgeAreReadByNobody(t *testing.T) {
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
	workspace.requireNobodyReads(t, instance)
	workspace.requireNotTheTenants(t, instance)
}

type panickingTransport struct{ http.RoundTripper }

func (transport panickingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/dicom-web") {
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

// A user's late image lands in the study another user is uploading, and that
// user sends its SOP Instance UID: in a file Orthanc refuses, for another
// patient, or in the very same file. The image does not become theirs, to read
// or to delete.
func TestALateImageIsNotTakenByItsUID(t *testing.T) {
	number := 920
	for _, sent := range []string{"refused", "another patient", "the same file"} {
		for _, landing := range []string{"before the request is accepted", "before Orthanc has it"} {
			if sent == "the same file" && landing == "before Orthanc has it" {
				continue // the two store the same instance at once: see UploadRequestLimit
			}
			t.Run(sent+", landing "+landing, func(t *testing.T) {
				number++
				workspace := newLifecycleWorkspace(t)
				late := tenantInstance(fmt.Sprint(number), "PATIENT-LATE")
				late.origin = "Plugins"
				deleted := uploadTestNow.Add(-time.Hour)
				workspace.uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: late.studyUID, UploadedByUserID: uploaderA.userID,
					Status: entity.UploadClosed, ClosedReason: entity.UploadClosedAbandoned, DeletedAt: &deleted, UploadedAt: deleted.Add(-time.Hour), ExpiresAt: uploadTestNow.Add(time.Hour)})
				if landing == "before Orthanc has it" {
					workspace.store.beforeStore = func() { workspace.push(late) }
				} else {
					workspace.uploads.BeforeTransition = func(entity.UploadTransition) {
						workspace.uploads.BeforeTransition = nil
						workspace.push(late)
					}
				}
				fake := late
				switch sent {
				case "refused":
					workspace.store.refuseWith = `{"00081198":{"vr":"SQ","Value":[{"00081155":{"vr":"UI","Value":["` + late.sopUID + `"]},"00081197":{"vr":"US","Value":[272]}}]},"00081199":{"vr":"SQ"}}`
				case "another patient":
					fake.patientID, fake.patientName = "FAKE", "FAKE"
				}
				workspace.upload(t, colleagueA, fake, true)
				workspace.store.refuseWith = ""
				workspace.requireNobodyOpens(t, late)
				for _, at := range []time.Duration{2 * time.Hour, 2*entity.UploadRetention() + time.Hour} {
					workspace.retain(t, uploadTestNow.Add(at))
					workspace.requireNobodyOpens(t, late)
				}
				require.True(t, slices.ContainsFunc(workspace.store.match(nil, late.studyUID, "", ""), func(held cachedInstance) bool { return held.id() == late.id() }),
					"it is not the colleague's to delete")
			})
		}
	}
}

// Continuing a live upload costs the same whatever it holds: no list of its
// study, and no record of what is recorded.
func TestContinuingAnUploadListsNothing(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("930", "PATIENT-SLICES")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/tools/find" {
			assert.Contains(t, string(body), "SOPInstanceUID\":", "the whole study is listed")
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		workspace.store.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	t.Setenv("ORTHANC_BASE_URL", upstream.URL)
	workspace.uploads.BeforeTransition = func(change entity.UploadTransition) {
		assert.LessOrEqual(t, len(change.Stored), 1, "recorded instances are recorded again")
	}
	for index, one := range series(instance, 0, 4) {
		require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, one, true).Code)
		require.Equal(t, index+1, workspace.lifetimes(t, instance.studyUID)[0].InstanceCount)
	}
}
