package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository/uploadtest"
)

// The retention job stops half way: before Orthanc deletes the study, or after
// it did and before the upload is closed. The next pass finishes the purge.
func TestAnInterruptedPurgeIsFinishedByTheNextPass(t *testing.T) {
	const study = "1.2.826.0.1.3680043.10.543.98"
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		failDelete bool // Orthanc refuses the deletion
		crash      bool // the process dies before the upload is closed
		wantReason entity.UploadClosedReason
	}{
		{name: "Orthanc does not delete", failDelete: true, wantReason: entity.UploadClosedDeleted},
		{name: "crash after the deletion", crash: true, wantReason: entity.UploadClosedMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orthanc := &retentionOrthanc{studies: map[string]string{"o-1": study}, instances: map[string]int{"o-1": 2}}
			failing := tc.failDelete
			uploads := &uploadtest.Memory{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					row := uploads.Get("u1")
					require.Equal(t, entity.UploadPurging, row.Status, "purging before Orthanc is touched")
					_, err := uploads.TransitionUpload(context.Background(), entity.AcceptUploadRequest("u1", now))
					require.ErrorIs(t, err, entity.ErrUploadTransitionLost, "no request is accepted during the purge")
					if failing {
						http.Error(w, "busy", http.StatusInternalServerError)
						return
					}
				}
				orthanc.ServeHTTP(w, r)
			}))
			defer server.Close()
			uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: study, UploadedByUserID: "uploader", ExpiresAt: now, InstanceCount: 2})
			audit := &auditSink{}
			clock := now
			job := &UploadRetention{Uploads: uploads, Owners: newSyncStore(), OrthancBaseURL: server.URL, Audit: audit, Now: func() time.Time { return clock }}
			if tc.crash {
				uploads.BeforeTransition = func(change entity.UploadTransition) {
					if change.To == entity.UploadClosed {
						panic("crash")
					}
				}
				require.Panics(t, func() { _, _ = job.RunOnce(context.Background()) })
				uploads.BeforeTransition = nil
			} else {
				report, err := job.RunOnce(context.Background())
				require.NoError(t, err)
				require.Equal(t, 1, report.Failed)
			}
			require.Equal(t, entity.UploadPurging, uploads.Get("u1").Status)
			require.Empty(t, audit.events)

			clock = now.Add(2 * entity.UploadSweepInterval)
			states, err := job.States(context.Background())
			require.NoError(t, err)
			require.Equal(t, "claimed=0 receiving=0 live=0 purging=1 closed=0 claimed_overdue=0 receiving_overdue=0 live_overdue=0 purging_overdue=1", states)

			failing = false
			report, err := job.RunOnce(context.Background())
			require.NoError(t, err)
			require.Equal(t, 1, report.Resumed)
			require.Zero(t, report.Failed)
			require.Equal(t, []string{"o-1"}, orthanc.deleted)
			require.Equal(t, entity.UploadClosed, uploads.Get("u1").Status)
			require.Equal(t, tc.wantReason, uploads.Get("u1").ClosedReason)
			require.Len(t, audit.events, 1)
		})
	}
}

// purgeStage is an expired upload of two instances and a retention job at now.
type purgeStage struct {
	uploads *uploadtest.Memory
	owners  *syncStore
	orthanc *retentionOrthanc
	job     *UploadRetention
	now     time.Time
}

const purgedStudy = "1.2.826.0.1.3680043.10.543.99"

func newPurgeStage(t *testing.T, onRequest func(*http.Request)) *purgeStage {
	stage := &purgeStage{uploads: &uploadtest.Memory{}, owners: newSyncStore(), now: time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC),
		orthanc: &retentionOrthanc{studies: map[string]string{"o-1": purgedStudy}, instances: map[string]int{"o-1": 2}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onRequest != nil {
			onRequest(r)
		}
		stage.orthanc.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	stage.uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: purgedStudy, UploadedByUserID: "uploader", ExpiresAt: stage.now, InstanceCount: 2})
	stage.job = &UploadRetention{Uploads: stage.uploads, Owners: stage.owners, OrthancBaseURL: server.URL, Audit: &auditSink{}, Now: func() time.Time { return stage.now }}
	return stage
}

// The tenant retrieves the study after its purge began and before Orthanc
// deletes it: the study is kept, and the promotion does not end the purge.
func TestARetrieveDuringAPurgeKeepsTheStudy(t *testing.T) {
	ctx := context.Background()
	var stage *purgeStage
	stage = newPurgeStage(t, func(r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/statistics") {
			require.NoError(t, stage.owners.InsertTenantStudy(ctx, "tenant-a", purgedStudy))
			_, err := stage.uploads.TransitionUpload(ctx, entity.PromoteUpload("u1", stage.now))
			require.ErrorIs(t, err, entity.ErrUploadTransitionLost)
		}
	})
	report, err := stage.job.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, report.Kept)
	require.Empty(t, stage.orthanc.deleted)
	require.Equal(t, entity.UploadClosedKept, stage.uploads.Get("u1").ClosedReason)
}

// A second api-pacs starts, and runs its first pass, during a purge.
func TestAPurgeUnderWayIsNotTakenOver(t *testing.T) {
	ctx := context.Background()
	var stage *purgeStage
	var second UploadRetentionReport
	stage = newPurgeStage(t, func(r *http.Request) {
		if r.Method == http.MethodDelete {
			var err error
			second, err = stage.job.RunOnce(ctx)
			require.NoError(t, err)
		}
	})
	report, err := stage.job.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, UploadRetentionReport{}, second)
	require.Equal(t, 1, report.Deleted)
	require.Equal(t, entity.UploadClosedDeleted, stage.uploads.Get("u1").ClosedReason)
}

// Uploads that cannot be purged are tried once a pass and do not keep the job
// from those behind them.
func TestFailingUploadsDoNotStarveTheOthers(t *testing.T) {
	stage := newPurgeStage(t, nil)
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		requests[string(body)]++
		if strings.HasPrefix(string(body), "failing") {
			http.Error(w, "broken", http.StatusInternalServerError)
			return
		}
		stage.orthanc.ServeHTTP(w, r)
	}))
	defer server.Close()
	stage.job.OrthancBaseURL, stage.job.BatchSize = server.URL, 2
	for _, id := range []string{"1", "2", "3"} {
		at := stage.now.Add(-time.Hour) // before u1
		for step, upload := range map[string]entity.StudyUpload{
			"purge":  {Status: entity.UploadPurging, InstanceCount: 1, LeaseUntil: &at},
			"settle": {Status: entity.UploadReceiving, LeaseUntil: &at},
			"claim":  {Status: entity.UploadClaimed},
		} {
			upload.ID, upload.StudyInstanceUID, upload.TenantID, upload.ExpiresAt = step+id, "failing-"+step+id, "tenant-a", at
			upload.UploadedAt = stage.now.Add(time.Minute - 2*time.Hour)
			stage.uploads.Add(upload)
		}
	}
	stage.uploads.Add(entity.StudyUpload{ID: "resumable", TenantID: "tenant-a", StudyInstanceUID: "gone", UploadedByUserID: "uploader",
		Status: entity.UploadPurging, InstanceCount: 1, ExpiresAt: stage.now, UploadedAt: stage.now.Add(-4 * time.Hour)})
	report, err := stage.job.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, 9, report.Failed)
	require.Equal(t, entity.UploadClosedMissing, stage.uploads.Get("resumable").ClosedReason)
	require.Equal(t, entity.UploadClosedDeleted, stage.uploads.Get("u1").ClosedReason)
	for study, count := range requests {
		if strings.HasPrefix(study, "failing") {
			require.Equal(t, 1, count, study)
		}
	}
}
