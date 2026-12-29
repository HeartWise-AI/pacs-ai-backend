package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
	"api-pacs/module/orthanc/infrastructure/service/types"
)

// Invented identifier: no exam of a real site.
const storedFactsStudy = "1.2.826.0.1.3680043.8.498.999900010001"

type storedFactsAPI struct {
	orthancAPITypes.OrthancAPIInterface
	modalities []string
}

func (api *storedFactsAPI) StudyStoredFacts(_ context.Context, modalityID, _, _ string) (orthancAPITypes.StudyStoredFacts, error) {
	api.modalities = append(api.modalities, modalityID)
	return orthancAPITypes.StudyStoredFacts{PACSSource: modalityID != "", LocalInstances: 5}, nil
}

type storedFactsModality struct {
	repository.OrthancCommandRepositoryInterface
	record entity.DICOMModality
}

func (modality storedFactsModality) SelectDICOMModalityByModalityID(context.Context, string, string) (entity.DICOMModality, error) {
	return modality.record, nil
}

type storedFactsUploads struct {
	LiveUploadSource
	uploaded bool
	err      error
}

func (uploads storedFactsUploads) SelectPrivateUploads(context.Context, []string) ([]entity.StudyUpload, error) {
	if uploads.err != nil {
		return nil, uploads.err
	}
	if uploads.uploaded {
		return []entity.StudyUpload{{StudyInstanceUID: storedFactsStudy}}, nil
	}
	return nil, nil
}

func TestStudyStoredFactsAsksTheTenantsModalityAndNeverForAnUpload(t *testing.T) {
	request := types.RetrieveModalityStudyBySeries{TenantID: "tenant-a", ModalityID: "pacs", StudyInstanceUID: storedFactsStudy}
	own := storedFactsModality{record: entity.DICOMModality{TenantID: "tenant-a", ModalityID: "pacs"}}

	t.Run("a study of the tenant's PACS is compared with it", func(t *testing.T) {
		api := &storedFactsAPI{}
		service := &OrthancCommandService{OrthancCommandRepositoryInterface: own, OrthancAPIInterface: api, LiveUploads: storedFactsUploads{}}
		facts, err := service.StudyStoredFacts(context.Background(), request)
		require.NoError(t, err)
		require.True(t, facts.PACSSource)
		require.Equal(t, []string{"pacs"}, api.modalities)
	})

	t.Run("a study a user uploaded is read from the local store only", func(t *testing.T) {
		api := &storedFactsAPI{}
		service := &OrthancCommandService{OrthancCommandRepositoryInterface: own, OrthancAPIInterface: api, LiveUploads: storedFactsUploads{uploaded: true}}
		facts, err := service.StudyStoredFacts(context.Background(), request)
		require.NoError(t, err)
		require.False(t, facts.PACSSource)
		require.Equal(t, []string{""}, api.modalities, "its identifier is not sent to the PACS")
	})

	t.Run("no modality given: the local store only, and no modality record is needed", func(t *testing.T) {
		api := &storedFactsAPI{}
		service := &OrthancCommandService{OrthancAPIInterface: api}
		_, err := service.StudyStoredFacts(context.Background(), types.RetrieveModalityStudyBySeries{TenantID: "tenant-a", StudyInstanceUID: storedFactsStudy})
		require.NoError(t, err)
		require.Equal(t, []string{""}, api.modalities)
	})

	t.Run("another tenant's modality is not asked", func(t *testing.T) {
		api := &storedFactsAPI{}
		foreign := storedFactsModality{record: entity.DICOMModality{TenantID: "tenant-b", ModalityID: "pacs"}}
		service := &OrthancCommandService{OrthancCommandRepositoryInterface: foreign, OrthancAPIInterface: api, LiveUploads: storedFactsUploads{}}
		_, err := service.StudyStoredFacts(context.Background(), request)
		require.EqualError(t, err, apiError.MissingRecord)
		require.Empty(t, api.modalities)
	})

	t.Run("uploads cannot be read: no answer rather than a guess", func(t *testing.T) {
		api := &storedFactsAPI{}
		service := &OrthancCommandService{OrthancCommandRepositoryInterface: own, OrthancAPIInterface: api, LiveUploads: storedFactsUploads{err: errors.New("connection reset")}}
		_, err := service.StudyStoredFacts(context.Background(), request)
		require.EqualError(t, err, apiError.DatabaseError)
		require.Empty(t, api.modalities)
	})
}
