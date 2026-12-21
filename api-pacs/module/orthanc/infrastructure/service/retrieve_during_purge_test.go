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
	retrieves int
	complete  func() bool
}

func (local *localCopy) RetrieveModalityStudyBySeries(context.Context, string, string, string, bool) ([]orthancAPITypes.QueryModalityResponse, error) {
	local.retrieves++
	if local.complete() {
		return nil, errors.New(apiError.DuplicateRecord)
	}
	return []orthancAPITypes.QueryModalityResponse{{}}, nil
}

// A retrieve finds the complete local copy that the purge of an expired
// upload is deleting: it waits and retrieves what the purge deleted.
func TestARetrieveWaitsForAPurgeAndFetchesTheStudyAgain(t *testing.T) {
	const study = "1.2.30.9"
	ctx := context.Background()
	now := time.Now()
	uploads := &uploadtest.Memory{}
	uploads.Add(entity.StudyUpload{ID: "u1", TenantID: "tenant-a", StudyInstanceUID: study, UploadedByUserID: "uploader", ExpiresAt: now, InstanceCount: 1})
	purging, err := uploads.TransitionUpload(ctx, entity.PurgeUpload("u1", now))
	require.NoError(t, err)
	local := &localCopy{complete: func() bool { return uploads.Get("u1").Status == entity.UploadPurging }}
	service := &OrthancCommandService{OrthancCommandRepositoryInterface: movableModality{}, OrthancTenantStudyRepositoryInterface: newSyncStore(), OrthancAPIInterface: local, LiveUploads: uploads}
	time.AfterFunc(2*purgePoll, func() {
		_, _ = uploads.TransitionUpload(ctx, entity.FinishPurge(purging, entity.UploadClosedDeleted, time.Now()))
	})
	jobs, err := service.RetrieveModalityStudyBySeries(ctx, types.RetrieveModalityStudyBySeries{TenantID: "tenant-a", ModalityID: "pacs", StudyInstanceUID: study})
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, 2, local.retrieves)

	// without a purge, a complete local copy is answered at once
	local.complete = func() bool { return true }
	_, err = service.RetrieveModalityStudyBySeries(ctx, types.RetrieveModalityStudyBySeries{TenantID: "tenant-a", ModalityID: "pacs", StudyInstanceUID: study})
	require.EqualError(t, err, apiError.DuplicateRecord)
	require.Equal(t, 3, local.retrieves)
}
