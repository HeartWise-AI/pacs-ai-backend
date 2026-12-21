package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	"api-pacs/module/orthanc/domain/entity"
)

type fakeLocalStore struct {
	orthancAPITypes.OrthancAPIInterface
	studies []orthancAPITypes.GetLocalResourceResponse
	deleted []string
}

func (store *fakeLocalStore) FindLocalResources(_ context.Context, request orthancAPITypes.QueryLocalResourceRequest) ([]orthancAPITypes.GetLocalResourceResponse, error) {
	if request.Level != "Study" || len(request.RequestedTags) != 1 || request.RequestedTags[0] != "StudyInstanceUID" {
		return nil, errors.New("unexpected local find")
	}
	return store.studies, nil
}

func (store *fakeLocalStore) DeleteLocalResources(_ context.Context, request orthancAPITypes.DeleteLocalResourcesRequest) error {
	store.deleted = append(store.deleted, request.Resources...)
	return nil
}

type fakeLiveUploads struct {
	live  map[string]bool
	asked []string
	err   error
}

func (uploads *fakeLiveUploads) SelectOpenUploads(_ context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error) {
	uploads.asked = studyInstanceUIDs
	if uploads.err != nil {
		return nil, uploads.err
	}
	var result []entity.StudyUpload
	for _, uid := range studyInstanceUIDs {
		if uploads.live[uid] {
			result = append(result, entity.StudyUpload{StudyInstanceUID: uid})
		}
	}
	return result, nil
}

func (uploads *fakeLiveUploads) SelectPrivateUploads(ctx context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error) {
	return uploads.SelectOpenUploads(ctx, studyInstanceUIDs)
}

func localStudy(id, uid string, age time.Duration) orthancAPITypes.GetLocalResourceResponse {
	return orthancAPITypes.GetLocalResourceResponse{
		ID:            id,
		LastUpdate:    time.Now().Add(-age).Format("20060102T150405"),
		RequestedTags: map[string]string{"StudyInstanceUID": uid},
	}
}

func TestClearLocalStudiesCacheKeepsLiveUploads(t *testing.T) {
	t.Setenv("ORTHANC_LOCAL_CACHE_EXPIRATION_IN_HOURS", "24")
	store := &fakeLocalStore{studies: []orthancAPITypes.GetLocalResourceResponse{
		localStudy("old-retrieved", "1.2.1", 48*time.Hour),
		localStudy("old-upload", "2.25.1", 5*24*time.Hour),
		localStudy("fresh-retrieved", "1.2.2", time.Hour),
	}}
	uploads := &fakeLiveUploads{live: map[string]bool{"2.25.1": true}}
	service := &OrthancCommandService{OrthancAPIInterface: store, LiveUploads: uploads}

	require.NoError(t, service.ClearLocalStudiesCache(context.Background()))
	require.Equal(t, []string{"old-retrieved"}, store.deleted)
	require.ElementsMatch(t, []string{"1.2.1", "2.25.1", "1.2.2"}, uploads.asked)
}

func TestClearLocalStudiesCacheDeletesNothingWhenUploadsCannotBeRead(t *testing.T) {
	store := &fakeLocalStore{studies: []orthancAPITypes.GetLocalResourceResponse{
		localStudy("old-upload", "2.25.1", 5*24*time.Hour),
	}}
	service := &OrthancCommandService{OrthancAPIInterface: store, LiveUploads: &fakeLiveUploads{err: errors.New("db down")}}
	require.Error(t, service.ClearLocalStudiesCache(context.Background()))
	require.Empty(t, store.deleted)

	service.LiveUploads = nil
	require.Error(t, service.ClearLocalStudiesCache(context.Background()))
	require.Empty(t, store.deleted)
}
