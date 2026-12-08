package repository

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/elastic/go-elasticsearch/v8/typedapi/core/index"

	"api-pacs/infrastructures/database/elasticsearch/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/module/elasticsearch/domain/entity"
	repositoryTypes "api-pacs/module/elasticsearch/infrastructure/repository/types"
)

// ElasticsearchCommandRepository handles elasticsearch command repository
type ElasticsearchCommandRepository struct {
	types.ElasticsearchDBHandlerInterface
}

// InsertAdminInviteLog insert admin invite log
func (repository *ElasticsearchCommandRepository) InsertAdminInviteLog(ctx context.Context, data repositoryTypes.CreateAdminInviteLog) (*index.Response, error) {
	adminInvite := entity.AdminInvite{
		TenantID:   data.TenantID,
		TenantName: data.TenantName,
		Email:      logredact.Pseudonym(data.TenantID, logredact.KindEmail, data.Email),
		Timestamp:  uint(time.Now().Unix()),
	}

	res, err := repository.ElasticsearchDBHandlerInterface.IndexDocument(ctx, adminInvite.GetModelName(), adminInvite)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	}

	return res, nil
}

// InsertAdminMemberLog insert admin member log
func (repository *ElasticsearchCommandRepository) InsertAdminMemberLog(ctx context.Context, data repositoryTypes.CreateAdminMemberLog) (*index.Response, error) {
	adminMember := entity.AdminMember{
		TenantID:      data.TenantID,
		TenantName:    data.TenantName,
		UserID:        data.UserID,
		Email:         logredact.Pseudonym(data.TenantID, logredact.KindEmail, data.Email),
		Name:          logredact.Pseudonym(data.TenantID, logredact.KindName, data.Name),
		Role:          data.Role,
		LicenseNo:     logredact.Pseudonym(data.TenantID, logredact.KindLicense, data.LicenseNo),
		Specialty:     data.Specialty,
		Action:        data.Action,
		ActorUserID:   data.ActorUserID,
		ActorRole:     data.ActorRole,
		PreviousState: data.PreviousState,
		NewState:      data.NewState,
		Reason:        data.Reason,
		Outcome:       data.Outcome,
		FailureReason: data.FailureReason,
		Timestamp:     uint(time.Now().Unix()),
	}

	res, err := repository.ElasticsearchDBHandlerInterface.IndexDocument(ctx, adminMember.GetModelName(), adminMember)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	}

	return res, nil
}

// InsertGetModalityStudyLog insert get modality study log
func (repository *ElasticsearchCommandRepository) InsertGetModalityStudyLog(ctx context.Context, data repositoryTypes.CreateGetModalityStudyLog) (*index.Response, error) {
	modalityStudy := entity.ModalityStudy{
		TenantID:   data.TenantID,
		TenantName: data.TenantName,
		ModalityID: data.ModalityID,
		UserID:     data.UserID,
		Email:      logredact.Pseudonym(data.TenantID, logredact.KindEmail, data.Email),
		Name:       logredact.Pseudonym(data.TenantID, logredact.KindName, data.Name),
		QueryID:    data.QueryID,
		Timestamp:  uint(time.Now().Unix()),
	}

	res, err := repository.ElasticsearchDBHandlerInterface.IndexDocument(ctx, modalityStudy.GetModelName(), modalityStudy)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	}

	return res, nil
}

// InsertLoginLog insert login log
func (repository *ElasticsearchCommandRepository) InsertLoginLog(ctx context.Context, data repositoryTypes.CreateLoginLog) (*index.Response, error) {
	login := entity.Login{
		SessionID:  entity.HashSessionID(data.SessionID),
		TenantID:   data.TenantID,
		TenantName: data.TenantName,
		UserID:     data.UserID,
		Email:      logredact.Pseudonym(data.TenantID, logredact.KindEmail, data.Email),
		Name:       logredact.Pseudonym(data.TenantID, logredact.KindName, data.Name),
		Role:       data.Role,
		Specialty:  data.Specialty,
		Timestamp:  uint(time.Now().Unix()),
	}

	res, err := repository.ElasticsearchDBHandlerInterface.IndexDocument(ctx, login.GetModelName(), login)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	}

	return res, nil
}

// InsertPredictInferenceModelLog predict inference model log
func (repository *ElasticsearchCommandRepository) InsertPredictInferenceModelLog(ctx context.Context, data repositoryTypes.CreatePredictInferenceModelLog) (*index.Response, error) {
	predictInferenceModel := entity.PredictInferenceModel{
		TenantID:           data.TenantID,
		TenantName:         data.TenantName,
		UserID:             data.UserID,
		Email:              logredact.Pseudonym(data.TenantID, logredact.KindEmail, data.Email),
		Name:               logredact.Pseudonym(data.TenantID, logredact.KindName, data.Name),
		ContainerID:        data.ContainerID,
		ContainerName:      data.ContainerName,
		InferenceModelID:   data.InferenceModelID,
		InferenceModelName: data.InferenceModelName,
		DockerImage:        data.DockerImage,
		Model:              data.Model,
		StudyInstanceUID:   logredact.Pseudonym(data.TenantID, logredact.KindStudy, data.StudyInstanceUID),
		SeriesInstanceUIDs: logredact.Pseudonyms(data.TenantID, logredact.KindSeries, data.SeriesInstanceUIDs),
		AdditionalMetadata: metadataKeys(data.AdditionalMetadata),
		Timestamp:          uint(time.Now().Unix()),
	}

	res, err := repository.ElasticsearchDBHandlerInterface.IndexDocument(ctx, predictInferenceModel.GetModelName(), predictInferenceModel)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	}

	return res, nil
}

// InsertRetrieveStudyLog insert retrieved study log
func (repository *ElasticsearchCommandRepository) InsertRetrieveStudyLog(ctx context.Context, data repositoryTypes.CreateRetrieveStudyLog) (*index.Response, error) {
	study := entity.RetrievedStudy{
		TenantID:         data.TenantID,
		TenantName:       data.TenantName,
		ModalityID:       data.ModalityID,
		UserID:           data.UserID,
		Email:            logredact.Pseudonym(data.TenantID, logredact.KindEmail, data.Email),
		Name:             logredact.Pseudonym(data.TenantID, logredact.KindName, data.Name),
		StudyInstanceUID: logredact.Pseudonym(data.TenantID, logredact.KindStudy, data.StudyInstanceUID),
		Timestamp:        uint(time.Now().Unix()),
	}

	res, err := repository.ElasticsearchDBHandlerInterface.IndexDocument(ctx, study.GetModelName(), study)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	}

	return res, nil
}

// InsertSignedConsentLog insert signed consent log
func (repository *ElasticsearchCommandRepository) InsertSignedConsentLog(ctx context.Context, data repositoryTypes.CreateSignedConsentLog) (*index.Response, error) {
	consent := entity.SignedConsent{
		TenantID:   data.TenantID,
		TenantName: data.TenantName,
		UserID:     data.UserID,
		Email:      logredact.Pseudonym(data.TenantID, logredact.KindEmail, data.Email),
		Timestamp:  uint(time.Now().Unix()),
	}

	res, err := repository.ElasticsearchDBHandlerInterface.IndexDocument(ctx, consent.GetModelName(), consent)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	}

	return res, nil
}

// InsertStoredCustomSeriesLog insert stored custom series log
func (repository *ElasticsearchCommandRepository) InsertStoredCustomSeriesLog(ctx context.Context, data repositoryTypes.CreateStoredCustomSeriesLog) (*index.Response, error) {
	storedCustomSeries := entity.StoredCustomSeries{
		TenantID:                data.TenantID,
		TenantName:              data.TenantName,
		UserID:                  data.UserID,
		Email:                   logredact.Pseudonym(data.TenantID, logredact.KindEmail, data.Email),
		Name:                    logredact.Pseudonym(data.TenantID, logredact.KindName, data.Name),
		ModalityID:              data.ModalityID,
		StudyInstanceUID:        logredact.Pseudonym(data.TenantID, logredact.KindStudy, data.StudyInstanceUID),
		SeriesInstanceUIDs:      logredact.Pseudonyms(data.TenantID, logredact.KindSeries, data.SeriesInstanceUIDs),
		PatientID:               logredact.Pseudonym(data.TenantID, logredact.KindPatient, data.PatientID),
		ModelName:               data.ModelName,
		ModelVersion:            data.ModelVersion,
		CustomSeriesInstanceUID: logredact.Pseudonym(data.TenantID, logredact.KindSeries, data.CustomSeriesInstanceUID),
		CustomSOPInstanceUID:    logredact.Pseudonym(data.TenantID, logredact.KindInstance, data.CustomSOPInstanceUID),
		Timestamp:               uint(time.Now().Unix()),
	}

	res, err := repository.ElasticsearchDBHandlerInterface.IndexDocument(ctx, storedCustomSeries.GetModelName(), storedCustomSeries)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	}

	return res, nil
}

// metadataKeys keeps only the names of a prediction's additional metadata:
// its values are clinical inputs (age, measurements) and stay out of the log.
func metadataKeys(metadata map[string]interface{}) map[string]interface{} {
	if len(metadata) == 0 {
		return nil
	}
	keys := make(map[string]interface{}, len(metadata))
	for key := range metadata {
		keys[key] = "[redacted]"
	}
	return keys
}
