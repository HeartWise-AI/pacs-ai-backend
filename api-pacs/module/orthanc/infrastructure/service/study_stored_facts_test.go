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
	"api-pacs/module/orthanc/infrastructure/service/types"
)

// Invented identifier: no exam of a real site.
const storedFactsStudy = "1.2.826.0.1.3680043.8.498.999900010001"

// storedFactsAPI records which modalities were asked; "pacs" lists the study.
type storedFactsAPI struct {
	orthancAPITypes.OrthancAPIInterface
	asked  [][]string
	series [][]string
}

func (api *storedFactsAPI) StudyStoredFacts(_ context.Context, modalityIDs []string, _, _ string, seriesInstanceUIDs []string) (orthancAPITypes.StudyStoredFacts, error) {
	api.asked = append(api.asked, modalityIDs)
	api.series = append(api.series, seriesInstanceUIDs)
	return orthancAPITypes.StudyStoredFacts{PACSSource: len(modalityIDs) > 0, LocalInstances: 5}, nil
}

// storedFactsModalities are the tenant's modality records, by modality ID.
type storedFactsModalities struct {
	repository.OrthancCommandRepositoryInterface
	records map[string]entity.DICOMModality
}

func (modalities storedFactsModalities) SelectDICOMModalityByModalityID(_ context.Context, _, modalityID string) (entity.DICOMModality, error) {
	record, known := modalities.records[modalityID]
	if !known {
		return entity.DICOMModality{}, errors.New(apiError.MissingRecord)
	}
	return record, nil
}

type storedFactsUploads struct {
	LiveUploadSource
	open []entity.StudyUpload
	err  error
}

func (uploads storedFactsUploads) SelectOpenUploads(context.Context, []string) ([]entity.StudyUpload, error) {
	return uploads.open, uploads.err
}

// SelectPrivateUploads also returns closed uploads of any tenant: the gate
// must not read it (review blocker 2).
func (uploads storedFactsUploads) SelectPrivateUploads(context.Context, []string) ([]entity.StudyUpload, error) {
	return []entity.StudyUpload{{TenantID: "tenant-b", StudyInstanceUID: storedFactsStudy, Status: entity.UploadClosed, ClosedReason: entity.UploadClosedAbandoned}}, nil
}

func storedFactsService(api *storedFactsAPI, uploads storedFactsUploads) *OrthancCommandService {
	return &OrthancCommandService{
		OrthancCommandRepositoryInterface: storedFactsModalities{records: map[string]entity.DICOMModality{
			"pacs":    {TenantID: "tenant-a", ModalityID: "pacs", CFindEnabled: true},
			"pacs-b":  {TenantID: "tenant-a", ModalityID: "pacs-b", CFindEnabled: true},
			"storer":  {TenantID: "tenant-a", ModalityID: "storer"},
			"foreign": {TenantID: "tenant-b", ModalityID: "foreign", CFindEnabled: true},
		}},
		OrthancAPIInterface: api, LiveUploads: uploads,
	}
}

func upload(tenantID string, status entity.UploadStatus) entity.StudyUpload {
	return entity.StudyUpload{
		TenantID: tenantID, StudyInstanceUID: storedFactsStudy, Status: status, InstanceCount: 4,
		StatusChangedAt: time.Now().Add(-time.Hour),
	}
}

// uploadWith is the tenant's live upload, changed.
func uploadWith(change func(*entity.StudyUpload)) []entity.StudyUpload {
	live := upload("tenant-a", entity.UploadLive)
	change(&live)
	return []entity.StudyUpload{live}
}

// Review blocker 2: only a finished upload of the asking tenant counts as an
// upload. One that is receiving or being deleted is under way, whoever's it
// is. A closed upload (abandoned, deleted, kept...) and another tenant's
// upload change nothing: the exam is compared with the PACS.
func TestStudyStoredFactsReportsOnlyAnOpenUploadAndOnlyTheTenantsOwnAsFinished(t *testing.T) {
	query := types.StudyStoredFactsQuery{TenantID: "tenant-a", StudyInstanceUID: storedFactsStudy, ModalityIDs: []string{"pacs"}}
	for name, tc := range map[string]struct {
		open []entity.StudyUpload
		want orthancAPITypes.StudyUploadState
	}{
		"no open upload (closed ones exist)": {nil, orthancAPITypes.UploadNone},
		"the tenant's upload, finished":      {[]entity.StudyUpload{upload("tenant-a", entity.UploadLive)}, orthancAPITypes.UploadFinished},
		"the tenant's upload, receiving":     {[]entity.StudyUpload{upload("tenant-a", entity.UploadReceiving)}, orthancAPITypes.UploadUnderWay},
		// "Finished" is the upload's own state, and nothing is written then.
		"the tenant's upload, its last request just ended": {uploadWith(func(u *entity.StudyUpload) { u.StatusChangedAt = time.Now() }), orthancAPITypes.UploadSettling},
		"the tenant's upload, a request still storing":     {uploadWith(func(u *entity.StudyUpload) { u.OpenRequests = 1 }), orthancAPITypes.UploadSettling},
		"the tenant's upload, a request that did not tell what it stored": {uploadWith(func(u *entity.StudyUpload) {
			soon := time.Now().Add(time.Hour)
			u.UncertainUntil = &soon
		}), orthancAPITypes.UploadSettling},
		"the tenant's finished upload beside one being deleted": {append(uploadWith(func(*entity.StudyUpload) {}), upload("tenant-b", entity.UploadPurging)), orthancAPITypes.UploadUnderWay},
		"the tenant's upload, being deleted":                    {[]entity.StudyUpload{upload("tenant-a", entity.UploadPurging)}, orthancAPITypes.UploadUnderWay},
		"the tenant's upload, nothing stored":                   {[]entity.StudyUpload{upload("tenant-a", entity.UploadClaimed)}, orthancAPITypes.UploadNone},
		"another tenant's upload, finished":                     {[]entity.StudyUpload{upload("tenant-b", entity.UploadLive)}, orthancAPITypes.UploadNone},
		"another tenant's upload, receiving":                    {[]entity.StudyUpload{upload("tenant-b", entity.UploadReceiving)}, orthancAPITypes.UploadUnderWay},
		"another tenant's upload, being deleted":                {[]entity.StudyUpload{upload("tenant-b", entity.UploadPurging)}, orthancAPITypes.UploadUnderWay},
	} {
		t.Run(name, func(t *testing.T) {
			api := &storedFactsAPI{}
			facts, err := storedFactsService(api, storedFactsUploads{open: tc.open}).StudyStoredFacts(context.Background(), query)
			require.NoError(t, err)
			require.Equal(t, tc.want, facts.Upload)
			require.Equal(t, [][]string{{"pacs"}}, api.asked, "an upload never keeps the exam from being compared with its PACS")
			require.True(t, facts.PACSSource)
		})
	}
}

// Someone asks to run on what they uploaded: a finished upload of the
// tenant, and only that, is not compared with any PACS.
func TestStudyStoredFactsLeavesAFinishedUploadAloneWhenAsked(t *testing.T) {
	query := types.StudyStoredFactsQuery{
		TenantID: "tenant-a", StudyInstanceUID: storedFactsStudy, ModalityIDs: []string{"pacs"}, UploadStandsAlone: true,
	}
	for name, tc := range map[string]struct {
		open  []entity.StudyUpload
		asked [][]string
	}{
		"the tenant's finished upload":      {[]entity.StudyUpload{upload("tenant-a", entity.UploadLive)}, [][]string{nil}},
		"the tenant's upload, receiving":    {[]entity.StudyUpload{upload("tenant-a", entity.UploadReceiving)}, [][]string{{"pacs"}}},
		"another tenant's finished upload":  {[]entity.StudyUpload{upload("tenant-b", entity.UploadLive)}, [][]string{{"pacs"}}},
		"no open upload (closed ones only)": {nil, [][]string{{"pacs"}}},
	} {
		t.Run(name, func(t *testing.T) {
			api := &storedFactsAPI{}
			_, err := storedFactsService(api, storedFactsUploads{open: tc.open}).StudyStoredFacts(context.Background(), query)
			require.NoError(t, err)
			require.Equal(t, tc.asked, api.asked)
		})
	}
}

func TestStudyStoredFactsAsksEveryModalityOfTheTenantThatAnswers(t *testing.T) {
	t.Run("every modality given is asked, and the picked series are passed on", func(t *testing.T) {
		api := &storedFactsAPI{}
		_, err := storedFactsService(api, storedFactsUploads{}).StudyStoredFacts(context.Background(), types.StudyStoredFactsQuery{
			TenantID: "tenant-a", StudyInstanceUID: storedFactsStudy, ModalityIDs: []string{"pacs", "", "pacs-b"},
			SeriesInstanceUIDs: []string{"s1"},
		})
		require.NoError(t, err)
		require.Equal(t, [][]string{{"pacs", "pacs-b"}}, api.asked)
		require.Equal(t, [][]string{{"s1"}}, api.series)
	})

	t.Run("a modality that is not the tenant's, is unknown or does not answer C-FIND is not asked, and is not taken for an absent PACS", func(t *testing.T) {
		for _, modalityID := range []string{"foreign", "gone", "storer"} {
			api := &storedFactsAPI{}
			facts, err := storedFactsService(api, storedFactsUploads{}).StudyStoredFacts(context.Background(), types.StudyStoredFactsQuery{
				TenantID: "tenant-a", StudyInstanceUID: storedFactsStudy, ModalityIDs: []string{modalityID},
			})
			require.NoError(t, err, modalityID)
			require.Equal(t, [][]string{nil}, api.asked, modalityID)
			require.True(t, facts.SourceUnanswered, modalityID)
		}
	})

	t.Run("no modality given: the local store only", func(t *testing.T) {
		api := &storedFactsAPI{}
		facts, err := (&OrthancCommandService{OrthancAPIInterface: api}).StudyStoredFacts(context.Background(), types.StudyStoredFactsQuery{
			TenantID: "tenant-a", StudyInstanceUID: storedFactsStudy,
		})
		require.NoError(t, err)
		require.False(t, facts.SourceUnanswered)
		require.Equal(t, [][]string{nil}, api.asked)
	})

	t.Run("uploads cannot be read: no answer rather than a guess", func(t *testing.T) {
		api := &storedFactsAPI{}
		_, err := storedFactsService(api, storedFactsUploads{err: errors.New("connection reset")}).StudyStoredFacts(context.Background(), types.StudyStoredFactsQuery{
			TenantID: "tenant-a", StudyInstanceUID: storedFactsStudy, ModalityIDs: []string{"pacs"},
		})
		require.EqualError(t, err, apiError.DatabaseError)
		require.Empty(t, api.asked)
	})
}
