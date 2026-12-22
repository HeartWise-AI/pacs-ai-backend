package repository

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
	domainRepository "api-pacs/module/orthanc/domain/repository"
	"api-pacs/module/orthanc/domain/repository/uploadtest"
)

// TestStudyUploadSQL runs the upload repository's SQL against a scratch
// PostgreSQL (uploadScratchDatabase); use a throwaway one.
func TestStudyUploadSQL(t *testing.T) {
	db := uploadScratchDatabase(t, uploadMigrations...)

	ctx := context.Background()
	uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}
	owners := &OrthancTenantStudyRepository{PostgresSQLDBHandlerInterface: db, DefaultTenantID: "tenant-a"}
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	claim := func(tenantID, userID, study string, at time.Time) (entity.StudyUpload, bool) {
		t.Helper()
		upload, created, err := uploads.ClaimUpload(ctx, entity.StudyUpload{
			TenantID: tenantID, StudyInstanceUID: study, UploadedByUserID: userID, UploadedByName: "Name " + userID,
			UploadedAt: at, ExpiresAt: at.Add(30 * 24 * time.Hour),
		})
		require.NoError(t, err)
		return upload, created
	}

	store := func(id string, count int, at time.Time) {
		t.Helper()
		accepted, err := uploads.TransitionUpload(ctx, entity.AcceptUploadRequest(id, at))
		require.NoError(t, err)
		var stored []string
		for index := range count {
			stored = append(stored, fmt.Sprintf("%s-%d", id[:8], index))
		}
		ended, err := uploads.TransitionUpload(ctx, entity.EndUploadRequest(accepted, stored, nil, true, at))
		require.NoError(t, err)
		_, err = uploads.TransitionUpload(ctx, entity.SettleUpload(ended, at))
		require.NoError(t, err)
	}
	purge := func(id string, at time.Time) {
		t.Helper()
		_, err := uploads.TransitionUpload(ctx, entity.PurgeUpload(id, at))
		require.NoError(t, err)
		_, err = uploads.TransitionUpload(ctx, entity.FinishPurge(id, entity.UploadClosedDeleted, at))
		require.NoError(t, err)
	}

	// first upload creates the record
	first, created := claim("tenant-a", "u1", "1.2.9.1", start)
	require.True(t, created)
	require.NotEmpty(t, first.ID)
	require.Equal(t, "Name u1", first.UploadedByName)
	require.True(t, first.ExpiresAt.Equal(start.Add(30*24*time.Hour)))
	require.Zero(t, first.InstanceCount)

	// a second claim of the same study returns the live record, same tenant or another
	again, created := claim("tenant-a", "u2", "1.2.9.1", start.Add(time.Hour))
	require.False(t, created)
	require.Equal(t, first.ID, again.ID)
	require.Equal(t, "u1", again.UploadedByUserID)
	foreign, created := claim("tenant-b", "u9", "1.2.9.1", start.Add(time.Hour))
	require.False(t, created, "one live upload per study across tenants")
	require.Equal(t, first.ID, foreign.ID)

	store(first.ID, 3, start.Add(5*time.Hour))
	second, _ := claim("tenant-a", "u2", "1.2.9.2", start.Add(2*time.Hour))
	store(second.ID, 1, start.Add(5*time.Hour))
	empty, _ := claim("tenant-a", "u2", "1.2.9.3", start.Add(3*time.Hour))
	other, _ := claim("tenant-b", "u9", "1.2.9.4", start.Add(4*time.Hour))
	store(other.ID, 2, start.Add(5*time.Hour))

	abandoned, err := uploads.SelectAbandonedUploads(ctx, start.Add(3*time.Hour), 10, nil)
	require.NoError(t, err)
	require.Len(t, abandoned, 1, "only the upload that stored nothing")
	require.Equal(t, empty.ID, abandoned[0].ID)
	abandoned, err = uploads.SelectAbandonedUploads(ctx, start.Add(3*time.Hour-time.Second), 10, nil)
	require.NoError(t, err)
	require.Empty(t, abandoned)

	live, err := uploads.SelectOpenUploads(ctx, []string{"1.2.9.1", "1.2.9.4", "1.2.9.404"})
	require.NoError(t, err)
	require.Len(t, live, 2)

	// lists: the user's or the tenant's, newest first, only uploads that stored something
	mine, err := uploads.ListUploads(ctx, "tenant-a", "u1")
	require.NoError(t, err)
	require.Len(t, mine, 1)
	require.Equal(t, 3, mine[0].InstanceCount)
	all, err := uploads.ListUploads(ctx, "tenant-a", "")
	require.NoError(t, err)
	require.Equal(t, []string{"1.2.9.2", "1.2.9.1"}, []string{all[0].StudyInstanceUID, all[1].StudyInstanceUID})
	require.NotEqual(t, empty.ID, all[0].ID)

	// hidden uploads: another tenant's are always hidden
	hidden, err := uploads.HasUploadsHiddenFrom(ctx, "tenant-a", "u1", true)
	require.NoError(t, err)
	require.True(t, hidden)
	require.NoError(t, owners.InsertTenantStudy(ctx, "tenant-b", "1.2.9.4"))
	hidden, err = uploads.HasUploadsHiddenFrom(ctx, "tenant-a", "u1", true)
	require.NoError(t, err)
	require.False(t, hidden, "view_all sees every upload of the tenant")
	hidden, err = uploads.HasUploadsHiddenFrom(ctx, "tenant-a", "u1", false)
	require.NoError(t, err)
	require.True(t, hidden, "u2's uploads are hidden from u1")

	// expiry
	expired, err := uploads.SelectExpiredUploads(ctx, start.Add(30*24*time.Hour+90*time.Minute), 10, nil)
	require.NoError(t, err)
	require.Len(t, expired, 1)
	require.Equal(t, first.ID, expired[0].ID)
	purge(first.ID, start.Add(31*24*time.Hour))
	live, err = uploads.SelectOpenUploads(ctx, []string{"1.2.9.1"})
	require.NoError(t, err)
	require.Empty(t, live)

	// a closed upload is not taken over by another user of the tenant: its results stay its uploader's
	refused, created := claim("tenant-a", "u2", "1.2.9.1", start.Add(40*24*time.Hour))
	require.False(t, created)
	require.Equal(t, first.ID, refused.ID)
	require.Equal(t, first.UploadedByUserID, refused.UploadedByUserID)
	require.NotNil(t, refused.DeletedAt)
	// the same uploader uploads it again, as a new upload
	revived, created := claim("tenant-a", first.UploadedByUserID, "1.2.9.1", start.Add(40*24*time.Hour))
	require.True(t, created)
	require.NotEqual(t, first.ID, revived.ID)
	require.Equal(t, first.UploadedByUserID, revived.UploadedByUserID)
	require.Zero(t, revived.InstanceCount)
	require.Nil(t, revived.DeletedAt)
	lifetimes, err := uploads.SelectTenantUploadsAnyState(ctx, "tenant-a", []string{"1.2.9.1"})
	require.NoError(t, err)
	require.Len(t, lifetimes, 2, "the first upload keeps its row")

	// a retrieve by the tenant closes its upload as promoted, not another tenant's
	require.NoError(t, owners.InsertTenantStudy(ctx, "tenant-b", "1.2.9.2"))
	live, err = uploads.SelectOpenUploads(ctx, []string{"1.2.9.2"})
	require.NoError(t, err)
	require.Len(t, live, 1)
	require.NoError(t, owners.InsertTenantStudy(ctx, "tenant-a", "1.2.9.2"))
	live, err = uploads.SelectOpenUploads(ctx, []string{"1.2.9.2"})
	require.NoError(t, err)
	require.Empty(t, live)
	promoted, err := uploads.SelectTenantUploadsAnyState(ctx, "tenant-a", []string{"1.2.9.2"})
	require.NoError(t, err)
	require.Len(t, promoted, 1)
	require.Equal(t, entity.UploadClosedPromoted, promoted[0].ClosedReason)

	// an upload abandoned by a colleague stored nothing and holds nothing
	_, err = uploads.TransitionUpload(ctx, entity.AbandonUpload(empty.ID, start.Add(9*time.Hour)))
	require.NoError(t, err)
	taken, created := claim("tenant-a", "u1", "1.2.9.3", start.Add(10*time.Hour))
	require.True(t, created)
	require.Equal(t, "u1", taken.UploadedByUserID)
}

// The instances an upload stored are recorded with the change that says so,
// counted once whatever is sent again, and forgotten once it is closed; those
// refused wait for their deletion.
func TestUploadInstancesSQL(t *testing.T) {
	db := uploadScratchDatabase(t, uploadMigrations...)
	ctx := context.Background()
	uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	upload, _, err := uploads.ClaimUpload(ctx, entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: "1.2.31.1", UploadedByUserID: "u1", UploadedAt: start, ExpiresAt: start.Add(time.Hour)})
	require.NoError(t, err)
	accepted, err := uploads.TransitionUpload(ctx, entity.AcceptUploadRequest(upload.ID, start))
	require.NoError(t, err)

	// requests that end at once: the settled count has them all
	const files = 12
	for range files - 1 {
		_, err := uploads.TransitionUpload(ctx, entity.AcceptUploadRequest(upload.ID, start))
		require.NoError(t, err)
	}
	var group sync.WaitGroup
	for index := range files {
		group.Go(func() {
			_, err := uploads.TransitionUpload(ctx, entity.EndUploadRequest(accepted, []string{"sent-again", fmt.Sprint(index)}, nil, true, start))
			assert.NoError(t, err)
		})
	}
	group.Wait()
	ended, err := uploads.SelectOpenUploads(ctx, []string{"1.2.31.1"})
	require.NoError(t, err)
	settled, err := uploads.TransitionUpload(ctx, entity.SettleUpload(ended[0], start))
	require.NoError(t, err)
	require.Equal(t, files+1, settled.InstanceCount)

	// an ended request does not end one of a later epoch
	later := start.Add(time.Minute)
	_, err = uploads.TransitionUpload(ctx, entity.AcceptUploadRequest(upload.ID, later))
	require.NoError(t, err)
	_, err = uploads.TransitionUpload(ctx, entity.EndUploadRequest(accepted, nil, nil, true, later))
	require.ErrorIs(t, err, entity.ErrUploadTransitionLost)
	idle := start.Add(2 * entity.UploadReceivingLease)
	settled, err = uploads.TransitionUpload(ctx, entity.SettleIdleUpload(settled, []string{"new"}, []string{"0", "1"}, idle))
	require.NoError(t, err)
	require.Equal(t, files, settled.InstanceCount)

	require.NoError(t, uploads.RefuseInstances(ctx, upload.ID, []string{"late", "new"}))
	refusing, err := uploads.SelectRefusingUploads(ctx, 10, nil)
	require.NoError(t, err)
	require.Len(t, refusing, 1)
	own, err := uploads.SelectUploadInstances(ctx, upload.ID, false)
	require.NoError(t, err)
	require.Len(t, own, files-1)
	_, err = uploads.TransitionUpload(ctx, entity.PurgeUpload(upload.ID, idle))
	require.NoError(t, err)
	_, err = uploads.TransitionUpload(ctx, entity.FinishPurge(upload.ID, entity.UploadClosedDeleted, idle))
	require.NoError(t, err)
	own, err = uploads.SelectUploadInstances(ctx, upload.ID, false)
	require.NoError(t, err)
	require.Empty(t, own)
	refused, err := uploads.SelectUploadInstances(ctx, upload.ID, true)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"late", "new"}, refused)
	refusing, err = uploads.SelectRefusingUploads(ctx, 10, []string{upload.ID})
	require.NoError(t, err)
	require.Empty(t, refusing)
	require.NoError(t, uploads.ForgetRefusedInstances(ctx, upload.ID, refused))
	refusing, err = uploads.SelectRefusingUploads(ctx, 10, nil)
	require.NoError(t, err)
	require.Empty(t, refusing)
}

// An instance is one upload's at a time: PostgreSQL and the in-memory store of
// the other tests agree on whose.
func TestAnInstanceIsOneUploadsSQL(t *testing.T) {
	db := uploadScratchDatabase(t, uploadMigrations...)
	ctx := context.Background()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for name, uploads := range map[string]domainRepository.OrthancStudyUploadRepositoryInterface{
		"postgresql": &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}, "memory": &uploadtest.Memory{},
	} {
		t.Run(name, func(t *testing.T) {
			claim := func(user string) entity.StudyUpload {
				upload, created, err := uploads.ClaimUpload(ctx, entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: "1.2.32.1", UploadedByUserID: user, UploadedAt: at, ExpiresAt: at.Add(24 * time.Hour)})
				require.NoError(t, err)
				require.True(t, created)
				return upload
			}
			ids := func(upload entity.StudyUpload, refused bool) []string {
				ids, err := uploads.SelectUploadInstances(ctx, upload.ID, refused)
				require.NoError(t, err)
				slices.Sort(ids)
				return ids
			}
			lease := func(upload entity.StudyUpload, at time.Time) bool {
				leased, err := uploads.LeaseRefusedDeletion(ctx, upload.ID, at, at.Add(entity.UploadPurgeLease))
				require.NoError(t, err)
				return leased
			}
			first := claim("a")
			later := at.Add(entity.AbandonedUploadAge)
			_, err := uploads.TransitionUpload(ctx, entity.AbandonUpload(first.ID, later))
			require.NoError(t, err)
			require.NoError(t, uploads.RefuseInstances(ctx, first.ID, []string{"1", "2", "2", "3"}))

			// one deletion at a time, and a retrieve sees it
			require.True(t, lease(first, later))
			require.False(t, lease(first, later.Add(time.Minute)))
			private, err := uploads.SelectPrivateUploads(ctx, []string{"1.2.32.1"})
			require.NoError(t, err)
			require.True(t, private[0].Deleting(later))
			require.False(t, private[0].Deleting(later.Add(entity.UploadPurgeLease)))
			require.True(t, lease(first, later.Add(entity.UploadPurgeLease)), "one that died")
			require.NoError(t, uploads.ForgetRefusedInstances(ctx, first.ID, []string{"3"}))
			require.True(t, lease(first, later), "it ended")
			require.NoError(t, uploads.ForgetRefusedInstances(ctx, first.ID, nil))

			second := claim("b")
			accepted, err := uploads.TransitionUpload(ctx, entity.AcceptUploadRequest(second.ID, at))
			require.NoError(t, err)
			require.False(t, lease(first, later), "the study is receiving instances")

			// one found in Orthanc stays refused, one stored anew does not
			changed, err := uploads.TransitionUpload(ctx, entity.FindInstances(accepted, []string{"1", "4"}, nil, at))
			require.NoError(t, err)
			require.Equal(t, 1, changed.InstanceCount)
			require.Equal(t, []string{"4"}, ids(second, false))
			changed, err = uploads.TransitionUpload(ctx, entity.EndUploadRequest(accepted, []string{"2", "2"}, nil, true, at))
			require.NoError(t, err)
			require.Equal(t, 2, changed.InstanceCount)
			require.Equal(t, []string{"2", "4"}, ids(second, false))
			require.Equal(t, []string{"1"}, ids(first, true))

			// an instance of the open upload cannot be refused by an earlier one
			require.NoError(t, uploads.RefuseInstances(ctx, first.ID, []string{"2", "5"}))
			require.Equal(t, []string{"2", "4"}, ids(second, false))
			require.Equal(t, []string{"1", "5"}, ids(first, true))
		})
	}
}
