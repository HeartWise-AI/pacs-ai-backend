package orthanc

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
)

func (workspace *lifecycleWorkspace) lifetimes(t *testing.T, study string) []entity.StudyUpload {
	t.Helper()
	uploads, err := workspace.uploads.SelectPrivateUploads(context.Background(), []string{study})
	require.NoError(t, err)
	return uploads
}

// Whatever ended the upload, no instance reaches Orthanc through it.
func TestAnUploadThatEndedTakesNoMoreInstances(t *testing.T) {
	claimed := entity.StudyUpload{ID: "u1", TenantID: "tenant-a", UploadedByUserID: uploaderA.userID,
		UploadedAt: uploadTestNow.Add(-time.Hour), ExpiresAt: uploadTestNow, InstanceCount: 1}
	for index, status := range []entity.UploadStatus{entity.UploadLive, entity.UploadPurging} {
		t.Run(fmt.Sprintf("expired and %s", status), func(t *testing.T) {
			workspace := newLifecycleWorkspace(t)
			instance := tenantInstance(fmt.Sprintf("81%d", index), "PATIENT-LATE")
			row := claimed
			row.Status, row.StudyInstanceUID = status, instance.studyUID
			workspace.uploads.Add(row)
			for _, user := range []workspaceUser{uploaderA, colleagueA} {
				got := workspace.upload(t, user, instance, true)
				require.Equal(t, http.StatusConflict, got.Code, got.Body.String())
				require.Equal(t, "STUDY_ALREADY_EXISTS", decodeAnswer(t, got).ErrorCode)
			}
			require.False(t, workspace.store.containsSOP(instance.sopUID))
			require.Equal(t, row.Status, workspace.uploads.Get("u1").Status)

			// once purged, the same exam is uploaded again as a new upload
			workspace.retain(t, uploadTestNow)
			require.Equal(t, entity.UploadClosed, workspace.uploads.Get("u1").Status)
			require.Equal(t, http.StatusConflict, workspace.upload(t, colleagueA, instance, true).Code, "its results are the uploader's")
			require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, instance, true).Code)
			lifetimes := workspace.lifetimes(t, instance.studyUID)
			require.Len(t, lifetimes, 2)
			require.NotEqual(t, "u1", lifetimes[0].ID)
			require.Equal(t, entity.UploadLive, lifetimes[0].Status)
			workspace.requireNotTheTenants(t, instance)
		})
	}
}

// The upload is closed under a request in flight. The lease prevents it; if it
// happens all the same, the client is refused and what landed stays private
// and is purged.
func TestInstancesLandingAfterTheUploadClosedAreRefusedAndPurged(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("820", "PATIENT-LATE")
	workspace.store.beforeStore = func() {
		open := workspace.lifetimes(t, instance.studyUID)
		require.Len(t, open, 1)
		require.Equal(t, entity.UploadReceiving, open[0].Status)
		_, err := workspace.uploads.TransitionUpload(context.Background(), entity.AbandonUpload(open[0].ID, uploadTestNow))
		require.ErrorIs(t, err, entity.ErrUploadTransitionLost, "the lease holds")
		_, err = workspace.uploads.TransitionUpload(context.Background(), entity.AbandonUpload(open[0].ID, uploadTestNow.Add(entity.UploadReceivingLease)))
		require.NoError(t, err)
	}
	got := workspace.upload(t, uploaderA, instance, true)
	require.Equal(t, http.StatusConflict, got.Code, got.Body.String())
	require.False(t, decodeAnswer(t, got).Success)
	require.True(t, workspace.store.containsSOP(instance.sopUID), "it landed")
	workspace.requireNotTheTenants(t, instance)
	last := workspace.audit.events[len(workspace.audit.events)-1]
	require.Equal(t, orthancService.UploadEventRefused, last.Event)

	workspace.retain(t, uploadTestNow)
	require.False(t, workspace.store.containsSOP(instance.sopUID), "the next pass purges it")
	workspace.requireNotTheTenants(t, instance)
}

// The tenant retrieves the study while its user is uploading it.
func TestAPromotionDuringARequestIsNotARefusal(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("821", "PATIENT-RETRIEVED")
	workspace.store.beforeStore = func() {
		workspace.owners.own("tenant-a", instance.studyUID)
		_, err := workspace.uploads.TransitionUpload(context.Background(), entity.PromoteUpload(workspace.lifetimes(t, instance.studyUID)[0].ID, uploadTestNow))
		require.NoError(t, err)
	}
	require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, instance, true).Code)
	require.Empty(t, workspace.lifetimes(t, instance.studyUID))
	require.True(t, contains(qidoStudies(t, workspace.do(t, plainA, http.MethodGet, "/proxy/orthanc/dicom-web/studies", nil, "")), instance.studyUID))
}

func TestParallelRequestsSettleOnTheFullCount(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("822", "PATIENT-PARALLEL")
	const files = 24
	codes := make([]int, files)
	var group sync.WaitGroup
	for index := range files {
		group.Go(func() {
			one := instance
			one.sopUID = fmt.Sprintf("%s.1.%d", instance.studyUID, index+1)
			codes[index] = workspace.upload(t, uploaderA, one, true).Code
		})
	}
	group.Wait()
	for _, code := range codes {
		require.Equal(t, http.StatusOK, code)
	}
	uploads := workspace.lifetimes(t, instance.studyUID)
	require.Len(t, uploads, 1)
	require.Equal(t, entity.UploadLive, uploads[0].Status)
	require.Equal(t, files, uploads[0].InstanceCount)
	require.Equal(t, files, uploads[0].AcceptedRequests)
	require.Zero(t, uploads[0].OpenRequests)
}

func TestARequestOrthancDidNotAnswerIsSettledByRetention(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("823", "PATIENT-BROKEN")
	workspace.store.beforeStore = func() { panic(http.ErrAbortHandler) }
	require.Equal(t, http.StatusBadGateway, workspace.upload(t, uploaderA, instance, true).Code)
	require.Equal(t, entity.UploadReceiving, workspace.lifetimes(t, instance.studyUID)[0].Status, "Orthanc may still be storing")

	workspace.store.instances = append(workspace.store.instances, instance) // it was
	workspace.retain(t, uploadTestNow.Add(30*time.Minute))
	require.Equal(t, entity.UploadReceiving, workspace.lifetimes(t, instance.studyUID)[0].Status)
	workspace.retain(t, uploadTestNow.Add(entity.UploadReceivingLease))
	settled := workspace.lifetimes(t, instance.studyUID)[0]
	require.Equal(t, entity.UploadLive, settled.Status)
	require.Equal(t, 1, settled.InstanceCount)
	workspace.requireNotTheTenants(t, instance)
}
