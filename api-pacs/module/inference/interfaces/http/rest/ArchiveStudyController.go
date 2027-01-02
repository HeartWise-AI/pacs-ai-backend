package rest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	inferenceService "api-pacs/module/inference/infrastructure/service"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const archiveMaxBodyBytes = 4 << 10

// ArchiveStudyService is what the archive routes need.
type ArchiveStudyService interface {
	ListPatientArchiveStudies(ctx context.Context, data serviceTypes.ListPatientArchiveStudies) (serviceTypes.PatientArchiveStudies, error)
	StartArchiveStudyRun(ctx context.Context, data serviceTypes.StartArchiveStudyRun) (serviceTypes.CreateStudyProcessingRunResult, error)
}

// ArchiveStudyController serves the internal archive routes
// (docs/archive-studies.md). The user is the one the guard put in the context.
type ArchiveStudyController struct {
	Service ArchiveStudyService
}

type archiveStudiesBody struct {
	PatientID string `json:"patientId"`
}

type archiveRunBody struct {
	PatientID        string `json:"patientId"`
	StudyInstanceUID string `json:"studyInstanceUid"`
}

type archiveStudyView struct {
	StudyInstanceUID string   `json:"studyInstanceUid"`
	StudyDate        string   `json:"studyDate"`
	StudyDescription string   `json:"studyDescription"`
	Modalities       []string `json:"modalities"`
	Runnable         bool     `json:"runnable"`
}

func writeArchive(w http.ResponseWriter, status int, message string, data interface{}) {
	w.Header().Set("Cache-Control", "no-store")
	response := viewmodels.HTTPResponseVM{Status: status, Success: status < 300, Message: message, Data: data}
	response.JSON(w)
}

func writeArchiveError(w http.ResponseWriter, err error) {
	code, status, message := "unavailable", http.StatusServiceUnavailable, "The archive could not be searched."
	switch {
	case errors.Is(err, inferenceService.ErrArchiveSearchFailed):
	case errors.Is(err, inferenceService.ErrArchiveStudyAlreadyRun):
		code, status, message = "already_run", http.StatusConflict, "The models were already run on this study."
	default:
		switch errorCodeInChain(err, apiError.InvalidPayload, apiError.MissingRecord, apiError.DuplicateRecord, apiError.MissingConfiguration) {
		case apiError.InvalidPayload:
			code, status, message = "invalid_request", http.StatusBadRequest, "Invalid archive request."
		case apiError.MissingRecord:
			code, status, message = "not_found", http.StatusNotFound, "No study of this patient that a model can read was found."
		case apiError.DuplicateRecord:
			code, status, message = "run_active", http.StatusConflict, "The models are already running on this study."
		case apiError.MissingConfiguration:
			code, message = "not_configured", "No archive is configured for this workspace."
		}
	}
	writeArchive(w, status, message, map[string]string{"error": code})
}

// decodeArchiveBody reads one JSON object and nothing after it.
func decodeArchiveBody(r *http.Request, target interface{}) error {
	decoder := json.NewDecoder(io.LimitReader(r.Body, archiveMaxBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errors.New(apiError.InvalidPayload)
	}
	return nil
}

func archiveIdentity(r *http.Request) (string, string, bool) {
	tenantID, _ := r.Context().Value(iamTypes.TenantIDCtx).(string)
	userID, _ := r.Context().Value(iamTypes.UserIDCtx).(string)
	return tenantID, userID, tenantID != "" && userID != ""
}

// ListStudies is POST /v1/internal/archive/studies. The patient ID is in the
// body, so no address or access log holds it.
func (controller *ArchiveStudyController) ListStudies(w http.ResponseWriter, r *http.Request) {
	tenantID, userID, ok := archiveIdentity(r)
	if !ok {
		writeArchive(w, http.StatusUnauthorized, "Authentication is required.", map[string]string{"error": "unauthorized"})
		return
	}
	var body archiveStudiesBody
	if err := decodeArchiveBody(r, &body); err != nil {
		writeArchiveError(w, errors.New(apiError.InvalidPayload))
		return
	}
	archive, err := controller.Service.ListPatientArchiveStudies(r.Context(), serviceTypes.ListPatientArchiveStudies{
		TenantID: tenantID, PatientID: body.PatientID, UserID: userID,
	})
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	studies := make([]archiveStudyView, 0, len(archive.Studies))
	for _, study := range archive.Studies {
		modalities := study.Modalities
		if modalities == nil {
			modalities = []string{}
		}
		studies = append(studies, archiveStudyView{
			StudyInstanceUID: study.StudyInstanceUID, StudyDate: study.StudyDate,
			StudyDescription: study.StudyDescription, Modalities: modalities, Runnable: study.Runnable,
		})
	}
	writeArchive(w, http.StatusOK, "Archive searched.", map[string]interface{}{"studies": studies, "truncated": archive.Truncated})
}

// RunStudy is POST /v1/internal/archive/studies/run, for one study.
func (controller *ArchiveStudyController) RunStudy(w http.ResponseWriter, r *http.Request) {
	tenantID, userID, ok := archiveIdentity(r)
	if !ok {
		writeArchive(w, http.StatusUnauthorized, "Authentication is required.", map[string]string{"error": "unauthorized"})
		return
	}
	var body archiveRunBody
	if err := decodeArchiveBody(r, &body); err != nil {
		writeArchiveError(w, errors.New(apiError.InvalidPayload))
		return
	}
	result, err := controller.Service.StartArchiveStudyRun(r.Context(), serviceTypes.StartArchiveStudyRun{
		TenantID: tenantID, PatientID: body.PatientID, StudyInstanceUID: body.StudyInstanceUID, UserID: userID,
	})
	if err != nil {
		if writeInferenceQuotaError(w, err) {
			return
		}
		writeArchiveError(w, err)
		return
	}
	models := make([]string, 0, len(result.Executions))
	for _, execution := range result.Executions {
		models = append(models, execution.ModelName)
	}
	writeArchive(w, http.StatusCreated, "Study retrieval and model run started.", map[string]interface{}{
		"runId": result.Run.ID, "models": models,
	})
}
