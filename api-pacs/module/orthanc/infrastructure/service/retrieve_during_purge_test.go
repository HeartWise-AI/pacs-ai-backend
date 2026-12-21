package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
	"api-pacs/module/orthanc/domain/repository/uploadtest"
	"api-pacs/module/orthanc/infrastructure/service/types"
)

type movableModality struct {
	repository.OrthancCommandRepositoryInterface
}

func (movableModality) SelectDICOMModalityByModalityID(_ context.Context, tenantID, modalityID string) (entity.DICOMModality, error) {
	return entity.DICOMModality{TenantID: tenantID, ModalityID: modalityID, CMoveEnabled: true}, nil
}

// localCopy answers a retrieve as the provider does: DuplicateRecord while
// the local copy is complete, a C-MOVE job once it is gone.
type localCopy struct {
	orthancAPITypes.OrthancAPIInterface
	calls    []string
	complete func() bool
	missing  bool // the modality does not have the study
}

func (local *localCopy) FindModalitySeriesByStudy(context.Context, string, string, string) ([]orthancAPITypes.QueryModalitySeriesAnswersResponse, error) {
	local.calls = append(local.calls, "find")
	if local.missing {
		return nil, errors.New(apiError.MissingRecord)
	}
	return nil, nil
}

func (local *localCopy) RetrieveModalityStudyBySeries(context.Context, string, string, string, bool) ([]orthancAPITypes.QueryModalityResponse, error) {
	local.calls = append(local.calls, "move")
	if local.complete() {
		return nil, errors.New(apiError.DuplicateRecord)
	}
	return []orthancAPITypes.QueryModalityResponse{{}}, nil
}

const retrievedStudy = "1.2.30.9"

func retrieveStage(t *testing.T) (*uploadtest.Memory, *syncStore, *localCopy, func(context.Context) ([]orthancAPITypes.QueryModalityResponse, error)) {
	t.Helper()
	now := time.Now()
	uploads, owners := &uploadtest.Memory{}, newSyncStore()
	uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: retrievedStudy, UploadedByUserID: "uploader", ExpiresAt: now, InstanceCount: 1})
	_, err := uploads.TransitionUpload(context.Background(), entity.PurgeUpload("u1", now))
	require.NoError(t, err)
	local := &localCopy{complete: func() bool { return uploads.Get("u1").Status == entity.UploadPurging }}
	service := &OrthancCommandService{OrthancCommandRepositoryInterface: movableModality{}, OrthancTenantStudyRepositoryInterface: owners, OrthancAPIInterface: local, LiveUploads: uploads}
	return uploads, owners, local, func(ctx context.Context) ([]orthancAPITypes.QueryModalityResponse, error) {
		return service.RetrieveModalityStudyBySeries(ctx, types.RetrieveModalityStudyBySeries{TenantID: "tenant-a", ModalityID: "pacs", StudyInstanceUID: retrievedStudy})
	}
}

// Nothing is moved while the purge of an expired upload may still delete it.
func TestARetrieveMovesNothingBeforeThePurgeIsOver(t *testing.T) {
	ctx := context.Background()
	uploads, owners, local, retrieve := retrieveStage(t)
	time.AfterFunc(2*purgePoll, func() {
		_, _ = uploads.TransitionUpload(ctx, entity.FinishPurge("u1", entity.UploadClosedDeleted, time.Now()))
	})
	jobs, err := retrieve(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, []string{"find", "move"}, local.calls, "moved once, after the purge")
	require.Equal(t, []string{"tenant-a"}, owners.ownersOf(retrievedStudy))

	// without a purge, a complete local copy is answered at once
	local.complete = func() bool { return true }
	_, err = retrieve(ctx)
	require.EqualError(t, err, apiError.DuplicateRecord)
}

// A purge that outlasts the wait: the retrieve fails and may be tried again,
// it does not answer that the study being deleted is there.
func TestARetrieveFailsWhileAPurgeGoesOn(t *testing.T) {
	defer func(wait time.Duration) { purgeWait = wait }(purgeWait)
	purgeWait = purgePoll
	_, owners, local, retrieve := retrieveStage(t)
	_, err := retrieve(context.Background())
	require.EqualError(t, err, apiError.OrthancError)
	require.Equal(t, []string{"find"}, local.calls, "nothing was moved")
	require.Equal(t, []string{"tenant-a"}, owners.ownersOf(retrievedStudy), "a purge resumed later keeps the study")

	purgeWait = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), purgePoll)
	defer cancel()
	_, err = retrieve(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotContains(t, local.calls, "move")
}

// An interrupted purge deletes nothing any more: nobody waits for its next pass.
func TestARetrieveDoesNotWaitForAnInterruptedPurge(t *testing.T) {
	uploads, _, local, retrieve := retrieveStage(t)
	lapsed := time.Now().Add(-time.Minute)
	interrupted := uploads.Get("u1")
	interrupted.LeaseUntil = &lapsed
	*uploads = uploadtest.Memory{}
	uploads.Add(interrupted)
	local.complete = func() bool { return false }
	_, err := retrieve(context.Background())
	require.NoError(t, err)
}

// Asking a modality for an uploaded study it does not have gives nobody the study.
func TestARetrieveOfAnUploadTheModalityDoesNotHave(t *testing.T) {
	_, owners, local, retrieve := retrieveStage(t)
	local.missing = true
	_, err := retrieve(context.Background())
	require.EqualError(t, err, apiError.MissingRecord)
	require.Empty(t, owners.ownersOf(retrievedStudy))
	require.NotContains(t, local.calls, "move")
}
