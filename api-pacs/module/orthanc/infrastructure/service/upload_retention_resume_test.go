package service

import (
	"context"
	"net/http"
	"net/http/httptest"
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

// The tenant retrieves the study while its upload is being purged.
func TestAPromotionDuringThePurgeWins(t *testing.T) {
	const study = "1.2.826.0.1.3680043.10.543.99"
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	server := httptest.NewServer(&retentionOrthanc{studies: map[string]string{}, instances: map[string]int{}})
	defer server.Close()
	uploads := &uploadtest.Memory{}
	uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: study, UploadedByUserID: "uploader", ExpiresAt: now, InstanceCount: 2})
	uploads.BeforeTransition = func(change entity.UploadTransition) {
		if change.Reason == entity.UploadClosedMissing {
			uploads.BeforeTransition = nil
			_, err := uploads.TransitionUpload(context.Background(), entity.PromoteUpload("u1", now))
			require.NoError(t, err)
		}
	}
	audit := &auditSink{}
	job := &UploadRetention{Uploads: uploads, Owners: newSyncStore(), OrthancBaseURL: server.URL, Audit: audit, Now: func() time.Time { return now }}
	report, err := job.RunOnce(context.Background())
	require.NoError(t, err)
	require.Zero(t, report.Failed+report.Missing)
	require.Equal(t, entity.UploadClosedPromoted, uploads.Get("u1").ClosedReason)
	require.Empty(t, audit.events)
}
