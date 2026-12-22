package service

import (
	"context"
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
}

func newLateStage(t *testing.T, before int, expires time.Duration) *lateStage {
	t.Helper()
	start := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	stage := &lateStage{uploads: &uploadtest.Memory{}, owners: newSyncStore(), orthanc: holding(lateStudy, "before", before, false), now: start}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		_, err = stage.requests.End(ctx, first, nil, http.StatusOK, answerNaming(stage.orthanc.ids()...))
		require.NoError(t, err)
		require.Equal(t, entity.UploadLive, stage.uploads.Get("u1").Status)
	}
	var err error
	stage.stale, err = stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", start))
	require.NoError(t, err)
	stage.now = start.Add(entity.UploadReceivingLease + time.Minute)
	return stage
}

// answerNaming is Orthanc's answer to a STOW-RS request that lists the instances.
func answerNaming(ids ...string) []byte {
	answer := `{"00081199":{"vr":"SQ","Value":[`
	for _, id := range ids {
		answer += `{"00081155":{"vr":"UI","Value":["` + sopOf(id) + `"]}},`
	}
	return []byte(strings.TrimSuffix(answer, ",") + "]}}")
}

func statusOf(answered bool) int {
	if answered {
		return http.StatusOK
	}
	return http.StatusBadGateway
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

			_, err = stage.requests.End(ctx, stage.stale, nil, statusOf(tc.certain), answerNaming([]string{"late-1", "late-2"}[:tc.stored]...))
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

// The upload ended, and a PACS sent the study, before a late request does: it
// is refused, and nothing is deleted on a guess, shown or made up.
func TestARequestAfterItsUploadEndedChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		before   int
		answered bool
		owned    bool
	}{
		{name: "abandoned", answered: true},
		{name: "abandoned, no answer"},
		{name: "deleted", before: 1, answered: true},
		{name: "deleted, the tenant retrieved the study", before: 1, answered: true, owned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage := newLateStage(t, tc.before, 30*time.Minute)
			ctx := context.Background()
			stage.now = stage.now.Add(entity.AbandonedUploadAge)
			stage.retain(t)
			ended := stage.uploads.Get("u1")
			require.Equal(t, entity.UploadClosed, ended.Status)
			stage.orthanc.store(lateStudy, "pushed", 50, true)
			stage.orthanc.store(lateStudy, "late", 5, false)
			if tc.owned {
				require.NoError(t, stage.owners.InsertTenantStudy(ctx, "tenant-b", lateStudy))
			}

			_, err := stage.requests.End(ctx, stage.stale, nil, statusOf(tc.answered), answerNaming("late-1", "late-2", "late-3", "late-4", "late-5"))
			if tc.owned {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrUploadRefused)
			}
			stage.now = stage.now.Add(2 * entity.UploadSweepInterval)
			stage.retain(t)
			require.Len(t, stage.orthanc.ids(), 55)
			private, err := stage.uploads.SelectPrivateUploads(ctx, []string{lateStudy})
			require.NoError(t, err)
			require.Equal(t, []entity.StudyUpload{ended}, private, "the ended upload keeps them private")
		})
	}
}

// A user's images land in the study while another user's upload of it is
// receiving, live, or left without an answer: they never become the other's.
func TestLateInstancesNeverJoinAnotherUsersUpload(t *testing.T) {
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		for _, state := range []string{"receiving", "live", "unanswered", "refused", "another patient"} {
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
				before, err := stage.requests.Begin(ctx, accepted)
				require.NoError(t, err)
				stage.orthanc.store(lateStudy, "other", 1, false)
				if state == "live" {
					_, err = stage.requests.End(ctx, accepted, nil, http.StatusOK, answerNaming("other-1"))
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
					settled, err := stage.requests.End(ctx, accepted, before, http.StatusOK, answerNaming("other-1"))
					require.NoError(t, err)
					require.Equal(t, 1, settled.InstanceCount)
				case "unanswered":
					_, err := stage.requests.End(ctx, accepted, before, http.StatusBadGateway, nil)
					require.NoError(t, err)
					stage.now = stage.now.Add(entity.UploadReceivingLease)
					stage.retain(t)
					require.Zero(t, stage.uploads.Get(other.ID).InstanceCount, "whose images they are is not known")
				case "refused": // the list of the refused ones names a late one
					refusal := strings.Replace(string(answerNaming("late-1")), "00081199", "00081198", 1)
					ended, err := stage.requests.End(ctx, accepted, before, http.StatusConflict, []byte(refusal))
					require.NoError(t, err)
					require.Zero(t, ended.InstanceCount)
				case "another patient": // stored under the SOP Instance UID of a late one
					stage.orthanc.instances = append(stage.orthanc.instances, heldInstance{id: "fake", study: lateStudy, sop: sopOf("late-1")})
					ended, err := stage.requests.End(ctx, accepted, before, http.StatusOK, answerNaming("late-1"))
					require.NoError(t, err)
					require.Zero(t, ended.InstanceCount)
					stage.orthanc.remove([]string{"fake"})
				}
				require.False(t, readable())

				_, err = stage.requests.End(ctx, stage.stale, nil, http.StatusOK, answerNaming("late-1", "late-2", "late-3"))
				require.ErrorIs(t, err, ErrUploadRefused)
				require.Len(t, stage.orthanc.ids(), 4)
				require.False(t, readable())
				stage.now = stage.now.Add(480 * time.Hour)
				stage.retain(t)
				for _, late := range []string{"late-1", "late-2", "late-3"} {
					require.Contains(t, stage.orthanc.ids(), late, "whose they are is not known")
				}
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
	_, err = stage.requests.End(ctx, stage.stale, nil, http.StatusOK, answerNaming("late-1"))
	require.NoError(t, err)
	require.Equal(t, entity.UploadReceiving, stage.uploads.Get("u1").Status)
	require.Equal(t, 1, stage.uploads.Get("u1").OpenRequests, "the later request is still open")

	// accepted half a lease later, in the same epoch
	stage.now = stage.now.Add(entity.UploadReceivingLease / 2)
	second, err := stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", stage.now))
	require.NoError(t, err)
	stage.now = stage.now.Add(entity.UploadReceivingLease / 2)
	stage.orthanc.store(lateStudy, "more", 2, false)
	_, err = stage.requests.End(ctx, current, nil, http.StatusOK, answerNaming("more-1"))
	require.NoError(t, err)
	require.Equal(t, 1, stage.uploads.Get("u1").OpenRequests)
	ended, err := stage.requests.End(ctx, second, nil, http.StatusOK, answerNaming("more-2"))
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
			_, err := stage.requests.End(ctx, stage.stale, nil, http.StatusBadGateway, nil)
			require.NoError(t, err)
			stage.now = start.Add(55 * time.Minute)
			next, err := stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", stage.now))
			require.NoError(t, err)
			stage.now = start.Add(entity.UploadReceivingLease + 5*time.Minute)
			stage.orthanc.store(lateStudy, "next", tc.stored, false)
			_, err = stage.requests.End(ctx, next, nil, http.StatusOK, answerNaming([]string{"next-1"}[:tc.stored]...))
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

// An image a PACS had sent before is answered as stored by Orthanc, which
// keeps the first copy: it does not become the upload's.
func TestAnInstanceAPACSStoredFirstIsNotTheUploads(t *testing.T) {
	stage := newLateStage(t, 0, 240*time.Hour)
	stage.now = stage.now.Add(-entity.UploadReceivingLease)
	stage.orthanc.store(lateStudy, "pushed", 2, true)
	ended, err := stage.requests.End(context.Background(), stage.stale, nil, http.StatusOK, answerNaming("pushed-1"))
	require.NoError(t, err)
	require.Equal(t, entity.UploadClaimed, ended.Status)
}

// An answered request that Orthanc cannot be asked about afterwards is left to
// the retention job, like an unanswered one.
func TestARequestWhoseInstancesCannotBeListed(t *testing.T) {
	stage := newLateStage(t, 0, 240*time.Hour)
	stage.now = stage.now.Add(-entity.UploadReceivingLease)
	ctx := context.Background()
	stage.orthanc.store(lateStudy, "new", 3, false)
	stage.orthanc.limit = 1
	ended, err := stage.requests.End(ctx, stage.stale, nil, http.StatusOK, answerNaming("new-1", "new-2", "new-3"))
	require.NoError(t, err)
	require.Equal(t, entity.UploadReceiving, ended.Status)
	require.NotNil(t, ended.UncertainUntil)
	stage.orthanc.limit = 0
	stage.now = stage.now.Add(2 * entity.UploadReceivingLease)
	stage.retain(t)
	require.Equal(t, 3, stage.uploads.Get("u1").InstanceCount)
}

// The answer is read whatever its format.
func TestTheInstancesOfAnXMLAnswer(t *testing.T) {
	stage := newLateStage(t, 0, 240*time.Hour)
	stage.now = stage.now.Add(-entity.UploadReceivingLease)
	stage.orthanc.store(lateStudy, "new", 2, false)
	answer := `<NativeDicomModel><DicomAttribute tag="00081199" vr="SQ"><Item number="1"><DicomAttribute tag="00081155" vr="UI"><Value number="1">` + sopOf("new-1") + `</Value></DicomAttribute></Item></DicomAttribute></NativeDicomModel>`
	ended, err := stage.requests.End(context.Background(), stage.stale, nil, http.StatusOK, []byte(answer))
	require.NoError(t, err)
	require.Equal(t, 1, ended.InstanceCount, "the one it names")
}
