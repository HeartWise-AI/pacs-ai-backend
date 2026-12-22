package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
	"api-pacs/module/orthanc/domain/repository/uploadtest"
	"api-pacs/module/orthanc/infrastructure/service/types"
)

const lateStudy = "1.2.30.4"

// lateStage is a user's upload whose only request, accepted at start, ends
// after the lease: the retention job has settled the upload meanwhile.
type lateStage struct {
	uploads  *uploadtest.Memory
	owners   *syncStore
	orthanc  *retentionOrthanc
	requests *UploadRequests
	job      *UploadRetention
	stale    entity.StudyUpload
	now      time.Time
	failing  bool
	onDelete func() // before an answered /tools/bulk-delete deletes
}

func newLateStage(t *testing.T, before int, expires time.Duration) *lateStage {
	t.Helper()
	start := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	stage := &lateStage{uploads: &uploadtest.Memory{}, owners: newSyncStore(), orthanc: holding(lateStudy, "before", before, false), now: start}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stage.failing && r.URL.Path == "/tools/bulk-delete" {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		if stage.onDelete != nil && r.URL.Path == "/tools/bulk-delete" {
			stage.onDelete()
		}
		stage.orthanc.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	clock := func() time.Time { return stage.now }
	stage.requests = &UploadRequests{Uploads: stage.uploads, Owners: stage.owners, OrthancBaseURL: server.URL, Now: clock}
	stage.job = &UploadRetention{Uploads: stage.uploads, Owners: stage.owners, OrthancBaseURL: server.URL, Now: clock}
	stage.uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: lateStudy, UploadedByUserID: "uploader",
		UploadedAt: start, ExpiresAt: start.Add(expires)})
	ctx := context.Background()
	if before > 0 {
		first, err := stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", start))
		require.NoError(t, err)
		_, err = stage.requests.End(ctx, first, stage.orthanc.ids(), true)
		require.NoError(t, err)
		require.Equal(t, entity.UploadLive, stage.uploads.Get("u1").Status)
	}
	var err error
	stage.stale, err = stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", start))
	require.NoError(t, err)
	stage.now = start.Add(entity.UploadReceivingLease + time.Minute)
	return stage
}

func (stage *lateStage) retain(t *testing.T) {
	t.Helper()
	report, err := stage.job.RunOnce(context.Background())
	require.NoError(t, err)
	require.Zero(t, report.Failed)
}

// A PACS sends the study after the retention job settled the upload. Whatever
// the late request stored, only that is the upload's.
func TestALateRequestAddsOnlyWhatItStored(t *testing.T) {
	for _, tc := range []struct {
		name           string
		before, stored int
		certain        bool
		status         entity.UploadStatus
	}{
		{"live, refused by Orthanc", 1, 0, true, entity.UploadLive},
		{"live, stored two", 1, 2, true, entity.UploadLive},
		{"live, no answer", 1, 0, false, entity.UploadReceiving},
		{"empty, refused by Orthanc", 0, 0, true, entity.UploadClaimed},
		{"empty, stored two", 0, 2, true, entity.UploadLive},
		{"empty, no answer", 0, 0, false, entity.UploadReceiving},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage := newLateStage(t, tc.before, 240*time.Hour)
			ctx := context.Background()
			own, _, gone, err := stage.job.instances().split(ctx, stage.stale, true)
			require.NoError(t, err)
			_, err = stage.uploads.TransitionUpload(ctx, entity.SettleIdleUpload(stage.stale, instanceIDs(own), gone, stage.now))
			require.NoError(t, err)
			stage.orthanc.store(lateStudy, "pushed", 50, true)
			stage.orthanc.store(lateStudy, "late", tc.stored, false)

			sops := []string{"late-1", "late-2"}[:tc.stored]
			_, err = stage.requests.End(ctx, stage.stale, sops, tc.certain)
			require.NoError(t, err)
			row := stage.uploads.Get("u1")
			require.Equal(t, tc.status, row.Status)
			require.Zero(t, row.OpenRequests)
			require.Equal(t, tc.before+tc.stored, row.InstanceCount)

			stage.now = stage.now.Add(entity.UploadReceivingLease)
			stage.retain(t)
			require.Equal(t, tc.before+tc.stored, stage.uploads.Get("u1").InstanceCount)
			stage.now = stage.now.Add(240 * time.Hour)
			stage.retain(t)
			require.Equal(t, entity.UploadClosed, stage.uploads.Get("u1").Status)
			require.Len(t, stage.orthanc.ids(), 50, "the PACS images stay, and only they")
		})
	}
}

// The upload ended, and a PACS sent the study, before a late request does.
func TestARequestAfterItsUploadEndedDeletesOnlyWhatItStored(t *testing.T) {
	for _, tc := range []struct {
		name    string
		before  int
		stored  int
		certain bool
		owned   bool
	}{
		{name: "abandoned, refused by Orthanc", certain: true},
		{name: "abandoned, stored five", stored: 5, certain: true},
		{name: "abandoned, no answer"},
		{name: "deleted, refused by Orthanc", before: 1, certain: true},
		{name: "deleted, stored five", before: 1, stored: 5, certain: true},
		{name: "deleted, the tenant retrieved the study", before: 1, stored: 5, certain: true, owned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage := newLateStage(t, tc.before, 30*time.Minute)
			ctx := context.Background()
			stage.now = stage.now.Add(entity.AbandonedUploadAge)
			stage.retain(t)
			require.Equal(t, entity.UploadClosed, stage.uploads.Get("u1").Status)
			stage.orthanc.store(lateStudy, "pushed", 50, true)
			stage.orthanc.store(lateStudy, "late", tc.stored, false)
			if tc.owned {
				require.NoError(t, stage.owners.InsertTenantStudy(ctx, "tenant-b", lateStudy))
			}

			_, err := stage.requests.End(ctx, stage.stale, []string{"late-1", "late-2", "late-3", "late-4", "late-5"}[:tc.stored], tc.certain)
			want := 50
			if tc.owned {
				require.NoError(t, err)
				want = 55
			} else {
				require.ErrorIs(t, err, ErrUploadRefused)
			}
			for range 2 {
				require.Len(t, stage.orthanc.ids(), want)
				stage.now = stage.now.Add(2 * entity.UploadSweepInterval)
				stage.retain(t)
			}
			private, err := stage.uploads.SelectPrivateUploads(ctx, []string{lateStudy})
			require.NoError(t, err)
			require.Len(t, private, 1, "no upload is made up for the study")
		})
	}
}

// Orthanc could not delete the instances of a late request: the retention job
// does, however many they are, and spares a purge under way or the study a
// tenant came to own.
func TestRefusedInstancesAreDeletedByTheRetentionJob(t *testing.T) {
	for name, owned := range map[string]bool{"unowned": false, "retrieved meanwhile": true} {
		t.Run(name, func(t *testing.T) {
			stage := newLateStage(t, 1, 30*time.Minute)
			ctx := context.Background()
			_, err := stage.uploads.TransitionUpload(ctx, entity.SettleIdleUpload(stage.stale, nil, nil, stage.now))
			require.NoError(t, err)
			_, err = stage.uploads.TransitionUpload(ctx, entity.PurgeUpload("u1", stage.now))
			require.NoError(t, err)
			stage.orthanc.store(lateStudy, "late", 5, false)
			stage.failing = true
			_, err = stage.requests.End(ctx, stage.stale, []string{"late-1", "late-2", "late-3", "late-4", "late-5"}, true)
			require.ErrorIs(t, err, ErrUploadRefused)
			require.Len(t, stage.orthanc.ids(), 6)
			if owned {
				require.NoError(t, stage.owners.InsertTenantStudy(ctx, "tenant-b", lateStudy))
			}
			stage.failing = false
			stage.now = stage.now.Add(entity.UploadSweepInterval)
			stage.retain(t)
			require.Equal(t, map[bool]int{false: 0, true: 6}[owned], len(stage.orthanc.ids()))
			refusing, err := stage.uploads.SelectRefusingUploads(ctx, 10, nil)
			require.NoError(t, err)
			require.Empty(t, refusing)
			require.Equal(t, entity.UploadClosed, stage.uploads.Get("u1").Status)
		})
	}
}

// A user's images land in the study while another user's upload of it is
// receiving, live, or left without an answer: they never become the other's.
func TestLateInstancesNeverJoinAnotherUsersUpload(t *testing.T) {
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		for _, state := range []string{"receiving", "live", "unanswered"} {
			t.Run(tenant+" "+state, func(t *testing.T) {
				stage := newLateStage(t, 0, 240*time.Hour)
				ctx := context.Background()
				_, err := stage.uploads.TransitionUpload(ctx, entity.AbandonUpload("u1", stage.now))
				require.NoError(t, err)
				other, created, err := stage.uploads.ClaimUpload(ctx, entity.StudyUpload{TenantID: tenant, StudyInstanceUID: lateStudy, UploadedByUserID: "other",
					UploadedAt: stage.now, ExpiresAt: stage.now.Add(240 * time.Hour)})
				require.NoError(t, err)
				require.True(t, created)
				accepted, err := stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest(other.ID, stage.now))
				require.NoError(t, err)
				stage.orthanc.store(lateStudy, "other", 1, false)
				if state == "live" {
					_, err = stage.requests.End(ctx, accepted, []string{"other-1"}, true)
					require.NoError(t, err)
				}
				stage.orthanc.store(lateStudy, "late", 3, false)
				readable := func() bool {
					own, others, _, err := stage.job.instances().split(ctx, stage.uploads.Get(other.ID), false)
					require.NoError(t, err)
					return len(own) > 0 && len(others) == 0
				}
				require.False(t, readable(), "the late images are in the study")
				switch state {
				case "receiving":
					settled, err := stage.requests.End(ctx, accepted, []string{"other-1"}, true)
					require.NoError(t, err)
					require.Equal(t, 1, settled.InstanceCount)
				case "unanswered":
					_, err := stage.requests.End(ctx, accepted, nil, false)
					require.NoError(t, err)
					stage.now = stage.now.Add(entity.UploadReceivingLease)
					stage.retain(t)
					require.Zero(t, stage.uploads.Get(other.ID).InstanceCount, "whose images they are is not known")
				}
				require.False(t, readable())

				_, err = stage.requests.End(ctx, stage.stale, []string{"late-1", "late-2", "late-3"}, true)
				require.ErrorIs(t, err, ErrUploadRefused)
				require.Equal(t, []string{"other-1"}, stage.orthanc.ids())
				require.Equal(t, state != "unanswered", readable())
			})
		}
	}
}

// A request that ends after its lease must not take a later request off the
// open ones, which would settle the upload while that one is storing; one that
// ends while later requests hold the lease must take itself off.
func TestAStaleRequestEndsItselfOnly(t *testing.T) {
	ctx := context.Background()
	stage := newLateStage(t, 0, 240*time.Hour)
	_, err := stage.uploads.TransitionUpload(ctx, entity.SettleIdleUpload(stage.stale, nil, nil, stage.now))
	require.NoError(t, err)
	current, err := stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", stage.now))
	require.NoError(t, err)
	stage.orthanc.store(lateStudy, "late", 1, false)
	_, err = stage.requests.End(ctx, stage.stale, []string{"late-1"}, true)
	require.NoError(t, err)
	require.Equal(t, entity.UploadReceiving, stage.uploads.Get("u1").Status)
	require.Equal(t, 1, stage.uploads.Get("u1").OpenRequests, "the later request is still open")

	// accepted half a lease later, in the same epoch
	stage.now = stage.now.Add(entity.UploadReceivingLease / 2)
	second, err := stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", stage.now))
	require.NoError(t, err)
	stage.now = stage.now.Add(entity.UploadReceivingLease / 2)
	stage.orthanc.store(lateStudy, "more", 2, false)
	_, err = stage.requests.End(ctx, current, []string{"more-1"}, true)
	require.NoError(t, err)
	require.Equal(t, 1, stage.uploads.Get("u1").OpenRequests)
	ended, err := stage.requests.End(ctx, second, []string{"more-2"}, true)
	require.NoError(t, err)
	require.Equal(t, entity.UploadLive, ended.Status)
	require.Equal(t, 3, ended.InstanceCount)
}

// A request got no answer. The next one ends once the first cannot be storing
// any more, but before the retention job looked for what it stored.
func TestALaterRequestDoesNotSettleAnUnansweredOne(t *testing.T) {
	for name, tc := range map[string]struct{ stored, want int }{"stored one": {1, 4}, "stored nothing": {0, 3}} {
		t.Run(name, func(t *testing.T) {
			stage := newLateStage(t, 0, 240*time.Hour)
			ctx := context.Background()
			start := stage.now.Add(-entity.UploadReceivingLease - time.Minute)
			stage.now = start
			stage.orthanc.store(lateStudy, "unanswered", 3, false)
			_, err := stage.requests.End(ctx, stage.stale, nil, false)
			require.NoError(t, err)
			stage.now = start.Add(55 * time.Minute)
			next, err := stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", stage.now))
			require.NoError(t, err)
			stage.now = start.Add(entity.UploadReceivingLease + 5*time.Minute)
			stage.orthanc.store(lateStudy, "next", tc.stored, false)
			_, err = stage.requests.End(ctx, next, []string{"next-1"}[:tc.stored], true)
			require.NoError(t, err)
			require.Equal(t, entity.UploadReceiving, stage.uploads.Get("u1").Status)

			stage.now = stage.now.Add(entity.UploadReceivingLease)
			stage.retain(t)
			row := stage.uploads.Get("u1")
			require.Equal(t, entity.UploadLive, row.Status)
			require.Equal(t, tc.want, row.InstanceCount)
			_, others, _, err := stage.job.instances().split(ctx, row, false)
			require.NoError(t, err)
			require.Empty(t, others, "its uploader reads it")
			stage.now = stage.now.Add(240 * time.Hour)
			stage.retain(t)
			require.Empty(t, stage.orthanc.ids())
		})
	}
}

// Orthanc set to cut its lists short (LimitFindInstances): nothing is
// concluded from one, whether to show, to purge or to forget.
func TestATruncatedListIsAnError(t *testing.T) {
	stage := newLateStage(t, 3, 30*time.Minute)
	ctx := context.Background()
	_, err := stage.uploads.TransitionUpload(ctx, entity.SettleIdleUpload(stage.stale, nil, nil, stage.now))
	require.NoError(t, err)
	stage.orthanc.store(lateStudy, "pushed", 2, true)
	stage.orthanc.limit = 3
	integrity := &UploadIntegrity{Uploads: func() repository.OrthancStudyUploadRepositoryInterface { return stage.uploads }, OrthancBaseURL: func() string { return stage.requests.OrthancBaseURL }}
	_, err = integrity.Intact(ctx, stage.uploads.Get("u1"))
	require.Error(t, err, "the PACS images are the ones left out")
	report, err := stage.job.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, report.Failed)
	require.Equal(t, entity.UploadPurging, stage.uploads.Get("u1").Status)
	require.Len(t, stage.orthanc.ids(), 5)

	stage.orthanc.limit = 0
	stage.now = stage.now.Add(entity.UploadSweepInterval)
	stage.retain(t)
	require.Equal(t, []string{"pushed-1", "pushed-2"}, stage.orthanc.ids())
}

// A tenant retrieves the study while the instances an ended upload refused are
// being deleted: nothing is moved, nor found complete, before that is over.
func TestARetrieveWaitsForTheDeletionOfRefusedInstances(t *testing.T) {
	stage := newLateStage(t, 0, 240*time.Hour)
	ctx := context.Background()
	_, err := stage.uploads.TransitionUpload(ctx, entity.AbandonUpload("u1", stage.now))
	require.NoError(t, err)
	stage.now = time.Now()
	stage.orthanc.store(lateStudy, "late", 5, false)
	require.NoError(t, stage.uploads.RefuseInstances(ctx, "u1", []string{"late-1", "late-2", "late-3", "late-4", "late-5"}))

	local := &localCopy{complete: func() bool {
		assert.Empty(t, stage.orthanc.ids(), "the copy looked at is about to be deleted")
		return false
	}}
	service := &OrthancCommandService{OrthancCommandRepositoryInterface: movableModality{}, OrthancTenantStudyRepositoryInterface: stage.owners, OrthancAPIInterface: local, LiveUploads: stage.uploads}
	retrieved := make(chan error, 1)
	stage.onDelete = func() {
		go func() {
			_, err := service.RetrieveModalityStudyBySeries(ctx, types.RetrieveModalityStudyBySeries{TenantID: "tenant-a", ModalityID: "pacs", StudyInstanceUID: lateStudy})
			retrieved <- err
		}()
		time.Sleep(3 * purgePoll)
	}
	stage.retain(t)
	require.NoError(t, <-retrieved)
	require.Equal(t, []string{"find", "move"}, local.calls)

	// and once a tenant owns the study, nothing is deleted
	stage.orthanc.store(lateStudy, "more", 1, false)
	require.NoError(t, stage.uploads.RefuseInstances(ctx, "u1", []string{"more-1"}))
	stage.retain(t)
	require.Equal(t, []string{"more-1"}, stage.orthanc.ids())
}
