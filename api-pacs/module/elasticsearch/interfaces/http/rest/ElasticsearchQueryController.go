package rest

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gocarina/gocsv"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	"api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/elasticsearch/application"
	"api-pacs/module/elasticsearch/domain/entity"
	serviceTypes "api-pacs/module/elasticsearch/infrastructure/service/types"
	types "api-pacs/module/elasticsearch/interfaces/http"
)

const maxSearchQueryLength = 128

// ElasticsearchQueryController request controller for record query
type ElasticsearchQueryController struct {
	application.ElasticsearchQueryServiceInterface
	// MedLog searches the AI usage log (index medlog_events in the view).
	// Nil answers that index with no records.
	MedLog MedLogSearcher
}

// MedLogSearcher runs a search on an Elasticsearch index.
type MedLogSearcher interface {
	SearchRaw(ctx context.Context, index string, body []byte) ([][]byte, error)
}

// maxMedLogRows bounds one admin view page of the AI usage log.
const maxMedLogRows = 1000

// SearchDocumentLogs search document logs from elasticsearch
func (controller *ElasticsearchQueryController) SearchDocumentLogs(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Context().Value(iamTypes.TenantIDCtx).(string)

	// required fields
	index := r.URL.Query().Get("index")
	if len(index) == 0 {
		response := viewmodels.HTTPResponseVM{
			Status:    http.StatusBadRequest,
			Success:   false,
			Message:   "Invalid index.",
			ErrorCode: errors.InvalidRequestPayload,
		}

		response.JSON(w)
		return
	}

	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if len(query) == 0 || len(query) > maxSearchQueryLength {
		response := viewmodels.HTTPResponseVM{
			Status:    http.StatusBadRequest,
			Success:   false,
			Message:   "Invalid query.",
			ErrorCode: errors.InvalidRequestPayload,
		}

		response.JSON(w)
		return
	}

	startDateStr := r.URL.Query().Get("startDate")
	startDate, err := time.Parse("2006-01-02", startDateStr)
	if err != nil {
		response := viewmodels.HTTPResponseVM{
			Status:    http.StatusBadRequest,
			Success:   false,
			Message:   "Invalid start date.",
			ErrorCode: errors.InvalidRequestPayload,
		}

		response.JSON(w)
		return
	}

	endDateStr := r.URL.Query().Get("endDate")
	endDate, err := time.Parse("2006-01-02", endDateStr)
	if err != nil {
		response := viewmodels.HTTPResponseVM{
			Status:    http.StatusBadRequest,
			Success:   false,
			Message:   "Invalid end date.",
			ErrorCode: errors.InvalidRequestPayload,
		}

		response.JSON(w)
		return
	}

	// set end date time to 23:59:59
	endDate = endDate.Add(time.Hour*23 + time.Minute*59 + time.Second*59)

	// option to export response to csv
	export := r.URL.Query().Get("export")
	isExport, _ := strconv.ParseBool(export)

	var login entity.Login
	var adminInvite entity.AdminInvite
	var adminMember entity.AdminMember
	var modalityStudy entity.ModalityStudy
	var predictInferenceModel entity.PredictInferenceModel
	var retrievedStudy entity.RetrievedStudy
	var signedConsent entity.SignedConsent
	var storedCustomSeries entity.StoredCustomSeries

	searchDocument := serviceTypes.SearchDocument{
		TenantID:  tenantID,
		Query:     query,
		StartDate: uint(startDate.Unix()),
		EndDate:   uint(endDate.Unix()),
	}

	// TODO: refactor with Go generics

	var logs interface{}
	var message string
	var indexName string

	switch index {
	case login.GetModelName():
		res, err := controller.ElasticsearchQueryServiceInterface.SearchLoginLogs(context.TODO(), searchDocument)
		if err != nil && err.Error() != errors.MissingRecord {
			var httpCode int
			var errorMsg string

			switch err.Error() {
			case errors.DatabaseError:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			default:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			}

			response := viewmodels.HTTPResponseVM{
				Status:    httpCode,
				Success:   false,
				Message:   errorMsg,
				ErrorCode: err.Error(),
			}

			response.JSON(w)
			return
		}

		logins := []types.LoginLogResponse{}

		for _, login := range res {
			logins = append(logins, types.LoginLogResponse{
				SessionID:  login.SessionID,
				TenantID:   login.TenantID,
				TenantName: login.TenantName,
				UserID:     login.UserID,
				Email:      login.Email,
				Name:       login.Name,
				Role:       login.Role,
				Specialty:  login.Specialty,
				Timestamp:  login.Timestamp,
			})
		}

		logs = logins
		message = "Successfully fetched search results for login logs."
		indexName = login.GetModelName()
	case adminInvite.GetModelName():
		res, err := controller.ElasticsearchQueryServiceInterface.SearchAdminInviteLogs(context.TODO(), searchDocument)
		if err != nil && err.Error() != errors.MissingRecord {
			var httpCode int
			var errorMsg string

			switch err.Error() {
			case errors.DatabaseError:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			default:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			}

			response := viewmodels.HTTPResponseVM{
				Status:    httpCode,
				Success:   false,
				Message:   errorMsg,
				ErrorCode: err.Error(),
			}

			response.JSON(w)
			return
		}

		adminInvites := []types.AdminInviteLogResponse{}

		for _, adminInvite := range res {
			adminInvites = append(adminInvites, types.AdminInviteLogResponse{
				TenantID:   adminInvite.TenantID,
				TenantName: adminInvite.TenantName,
				Email:      adminInvite.Email,
				Timestamp:  adminInvite.Timestamp,
			})
		}

		logs = adminInvites
		message = "Successfully fetched search results for admin invite logs."
		indexName = adminInvite.GetModelName()
	case adminMember.GetModelName():
		res, err := controller.ElasticsearchQueryServiceInterface.SearchAdminMemberLogs(context.TODO(), searchDocument)
		if err != nil && err.Error() != errors.MissingRecord {
			var httpCode int
			var errorMsg string

			switch err.Error() {
			case errors.DatabaseError:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			default:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			}

			response := viewmodels.HTTPResponseVM{
				Status:    httpCode,
				Success:   false,
				Message:   errorMsg,
				ErrorCode: err.Error(),
			}

			response.JSON(w)
			return
		}

		adminMembers := []types.AdminMemberLogResponse{}

		for _, adminMember := range res {
			adminMembers = append(adminMembers, types.AdminMemberLogResponse{
				TenantID:      adminMember.TenantID,
				TenantName:    adminMember.TenantName,
				UserID:        adminMember.UserID,
				Email:         adminMember.Email,
				Name:          adminMember.Name,
				Role:          adminMember.Role,
				LicenseNo:     adminMember.LicenseNo,
				Specialty:     adminMember.Specialty,
				Action:        adminMember.Action,
				ActorUserID:   adminMember.ActorUserID,
				ActorRole:     adminMember.ActorRole,
				PreviousState: adminMember.PreviousState,
				NewState:      adminMember.NewState,
				Reason:        adminMember.Reason,
				Outcome:       adminMember.Outcome,
				FailureReason: adminMember.FailureReason,
				Timestamp:     adminMember.Timestamp,
			})

		}

		logs = adminMembers
		message = "Successfully fetched search results for admin member logs."
		indexName = adminMember.GetModelName()
	case modalityStudy.GetModelName():
		res, err := controller.ElasticsearchQueryServiceInterface.SearchModalityStudyLogs(context.TODO(), searchDocument)
		if err != nil && err.Error() != errors.MissingRecord {
			var httpCode int
			var errorMsg string

			switch err.Error() {
			case errors.DatabaseError:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			default:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			}

			response := viewmodels.HTTPResponseVM{
				Status:    httpCode,
				Success:   false,
				Message:   errorMsg,
				ErrorCode: err.Error(),
			}

			response.JSON(w)
			return
		}

		modalityStudies := []types.ModalityStudyLogResponse{}

		for _, modalityStudy := range res {
			modalityStudies = append(modalityStudies, types.ModalityStudyLogResponse{
				TenantID:   modalityStudy.TenantID,
				TenantName: modalityStudy.TenantName,
				ModalityID: modalityStudy.ModalityID,
				UserID:     modalityStudy.UserID,
				Email:      modalityStudy.Email,
				Name:       modalityStudy.Name,
				QueryID:    modalityStudy.QueryID,
				Timestamp:  modalityStudy.Timestamp,
			})
		}

		logs = modalityStudies
		message = "Successfully fetched search results for modality study logs."
		indexName = modalityStudy.GetModelName()
	case predictInferenceModel.GetModelName():
		res, err := controller.ElasticsearchQueryServiceInterface.SearchPredictInferenceModelLogs(context.TODO(), searchDocument)
		if err != nil && err.Error() != errors.MissingRecord {
			var httpCode int
			var errorMsg string
			switch err.Error() {
			case errors.DatabaseError:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			default:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			}
			response := viewmodels.HTTPResponseVM{
				Status:    httpCode,
				Success:   false,
				Message:   errorMsg,
				ErrorCode: err.Error(),
			}
			response.JSON(w)
			return
		}

		predictInferenceModels := []types.PredictInferenceModelLogResponse{}
		for _, predictInferenceModel := range res {
			predictInferenceModels = append(predictInferenceModels, types.PredictInferenceModelLogResponse{
				TenantID:           predictInferenceModel.TenantID,
				TenantName:         predictInferenceModel.TenantName,
				UserID:             predictInferenceModel.UserID,
				Email:              predictInferenceModel.Email,
				Name:               predictInferenceModel.Name,
				ContainerID:        predictInferenceModel.ContainerID,
				ContainerName:      predictInferenceModel.ContainerName,
				InferenceModelID:   predictInferenceModel.InferenceModelID,
				InferenceModelName: predictInferenceModel.InferenceModelName,
				DockerImage:        predictInferenceModel.DockerImage,
				Model:              predictInferenceModel.Model,
				StudyInstanceUID:   predictInferenceModel.StudyInstanceUID,
				SeriesInstanceUIDs: predictInferenceModel.SeriesInstanceUIDs,
				AdditionalMetadata: predictInferenceModel.AdditionalMetadata,
				Timestamp:          predictInferenceModel.Timestamp,
			})
		}

		logs = predictInferenceModels
		message = "Successfully fetched search results for predict inference model logs."
		indexName = predictInferenceModel.GetModelName()
	case retrievedStudy.GetModelName():
		res, err := controller.ElasticsearchQueryServiceInterface.SearchRetrievedStudyLogs(context.TODO(), searchDocument)
		if err != nil && err.Error() != errors.MissingRecord {
			var httpCode int
			var errorMsg string

			switch err.Error() {
			case errors.DatabaseError:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			default:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			}

			response := viewmodels.HTTPResponseVM{
				Status:    httpCode,
				Success:   false,
				Message:   errorMsg,
				ErrorCode: err.Error(),
			}

			response.JSON(w)
			return
		}

		retrievedStudies := []types.RetrievedStudyLogResponse{}

		for _, retrievedStudy := range res {
			retrievedStudies = append(retrievedStudies, types.RetrievedStudyLogResponse{
				TenantID:         retrievedStudy.TenantID,
				TenantName:       retrievedStudy.TenantName,
				ModalityID:       retrievedStudy.ModalityID,
				UserID:           retrievedStudy.UserID,
				Email:            retrievedStudy.Email,
				Name:             retrievedStudy.Name,
				StudyInstanceUID: retrievedStudy.StudyInstanceUID,
				Timestamp:        retrievedStudy.Timestamp,
			})
		}

		logs = retrievedStudies
		message = "Successfully fetched search results for retrieved study logs."
		indexName = retrievedStudy.GetModelName()
	case signedConsent.GetModelName():
		res, err := controller.ElasticsearchQueryServiceInterface.SearchSignedConsentLogs(context.TODO(), searchDocument)
		if err != nil && err.Error() != errors.MissingRecord {
			var httpCode int
			var errorMsg string

			switch err.Error() {
			case errors.DatabaseError:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			default:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			}

			response := viewmodels.HTTPResponseVM{
				Status:    httpCode,
				Success:   false,
				Message:   errorMsg,
				ErrorCode: err.Error(),
			}

			response.JSON(w)
			return
		}

		signedConsents := []types.SignedConsentLogResponse{}

		for _, signedConsent := range res {
			signedConsents = append(signedConsents, types.SignedConsentLogResponse{
				TenantID:   signedConsent.TenantID,
				TenantName: signedConsent.TenantName,
				UserID:     signedConsent.UserID,
				Email:      signedConsent.Email,
				Timestamp:  signedConsent.Timestamp,
			})
		}

		logs = signedConsents
		message = "Successfully fetched search results for signed consent logs."
		indexName = signedConsent.GetModelName()
	case storedCustomSeries.GetModelName():
		res, err := controller.ElasticsearchQueryServiceInterface.SearchStoredCustomSeriesLogs(context.TODO(), searchDocument)
		if err != nil && err.Error() != errors.MissingRecord {
			var httpCode int
			var errorMsg string
			switch err.Error() {
			case errors.DatabaseError:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			default:
				httpCode = http.StatusInternalServerError
				errorMsg = "Database error."
			}

			response := viewmodels.HTTPResponseVM{
				Status:    httpCode,
				Success:   false,
				Message:   errorMsg,
				ErrorCode: err.Error(),
			}

			response.JSON(w)
			return
		}

		storedCustomSeriesLogs := []types.StoredCustomSeriesLogResponse{}
		for _, storedCustomSeries := range res {
			storedCustomSeriesLogs = append(storedCustomSeriesLogs, types.StoredCustomSeriesLogResponse{
				TenantID:                storedCustomSeries.TenantID,
				TenantName:              storedCustomSeries.TenantName,
				UserID:                  storedCustomSeries.UserID,
				Email:                   storedCustomSeries.Email,
				Name:                    storedCustomSeries.Name,
				ModalityID:              storedCustomSeries.ModalityID,
				StudyInstanceUID:        storedCustomSeries.StudyInstanceUID,
				SeriesInstanceUIDs:      storedCustomSeries.SeriesInstanceUIDs,
				PatientID:               storedCustomSeries.PatientID,
				ModelName:               storedCustomSeries.ModelName,
				ModelVersion:            storedCustomSeries.ModelVersion,
				CustomSeriesInstanceUID: storedCustomSeries.CustomSeriesInstanceUID,
				CustomSOPInstanceUID:    storedCustomSeries.CustomSOPInstanceUID,
				Timestamp:               storedCustomSeries.Timestamp,
			})
		}
		logs = storedCustomSeriesLogs
		message = "Successfully fetched search results for stored custom series logs."
		indexName = storedCustomSeries.GetModelName()
	case medlog.AdminIndex:
		rows := []medlog.Row{}
		if controller.MedLog != nil {
			documents, err := controller.MedLog.SearchRaw(r.Context(), medlog.IndexName(tenantID),
				medlog.SearchQuery(tenantID, query, startDate, endDate, maxMedLogRows))
			if err != nil {
				response := viewmodels.HTTPResponseVM{
					Status:    http.StatusInternalServerError,
					Success:   false,
					Message:   "Database error.",
					ErrorCode: errors.DatabaseError,
				}
				response.JSON(w)
				return
			}
			for _, document := range documents {
				if row, err := medlog.RowOf(document); err == nil {
					rows = append(rows, row)
				}
			}
		}
		logs = rows
		message = "Successfully fetched search results for AI usage logs."
		indexName = medlog.AdminIndex
	default:
		response := viewmodels.HTTPResponseVM{
			Status:    http.StatusNotFound,
			Success:   false,
			Message:   "No records found.",
			ErrorCode: errors.MissingRecord,
		}

		response.JSON(w)
		return
	}

	if !isExport {
		response := viewmodels.HTTPResponseVM{
			Status:  http.StatusOK,
			Success: true,
			Message: message,
			Data:    logs,
		}

		response.JSON(w)
		return
	}

	// return csv file
	filename := fmt.Sprintf("%s_export_%s.csv", time.Now().Format("2006-01-02"), indexName)

	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment;filename=%s", filename))

	err = gocsv.Marshal(logs, w)
	if err != nil {
		response := viewmodels.HTTPResponseVM{
			Status:    http.StatusInternalServerError,
			Success:   false,
			Message:   "Failed to generate CSV file.",
			ErrorCode: errors.ServerError,
		}
		response.JSON(w)
		return
	}

	w.WriteHeader(http.StatusOK)
}
