package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const viewerModelRunMaxBodyBytes = 256 << 10

// ViewerModelRunRequest is the optional body of POST .../models/{modelId}/run.
type ViewerModelRunRequest struct {
	SeriesInstanceUIDs []string `json:"seriesInstanceUIDs"`
	Modality           string   `json:"modality"`
	// RunPhase is the procedure phase the user declared for the picked series
	// (series picker). Absent: study-service decides, as before.
	RunPhase string `json:"runPhase,omitempty"`
	// Origin says what in the viewer started the run: viewer-request (a
	// click, the default), upload-autorun or wake-run. AI usage log only.
	Origin string `json:"origin,omitempty"`
}

// viewerRunOrigins are the origins a viewer may claim for its run.
var viewerRunOrigins = map[string]bool{"": true, "viewer-request": true, "upload-autorun": true, "wake-run": true}

// ViewerUploadChecker tells whether a study is a live user upload of the
// tenant (tenant_study_uploads).
type ViewerUploadChecker interface {
	IsLiveTenantUpload(ctx context.Context, tenantID, studyInstanceUID string) (bool, error)
}

// checkedViewerOrigin keeps upload-autorun only for a study the tenant
// uploaded; any other claim of it is recorded as client-upload-autorun, which
// the AI usage log shows as viewer-request with x-client_origin. wake-run has
// no server-side record and is logged as client-claimed (medlog.Build).
func checkedViewerOrigin(ctx context.Context, uploads ViewerUploadChecker, tenantID, studyInstanceUID, origin string) string {
	if origin != medlog.OriginUploadAutorun {
		return origin
	}
	if uploads != nil {
		uploaded, err := uploads.IsLiveTenantUpload(ctx, tenantID, strings.TrimSpace(studyInstanceUID))
		if err == nil && uploaded {
			return origin
		}
		if err != nil {
			log.Printf("[Viewer run] upload check failed, origin logged as client-claimed: %v", err)
		}
	}
	return medlog.OriginClaimedUploadAutorun
}

// ViewerModelRunResponse is returned with 201 after a viewer run is created.
type ViewerModelRunResponse struct {
	RunID        string                                         `json:"runId"`
	RunNumber    int                                            `json:"runNumber"`
	Trigger      entity.InferenceIngestionProcessingRunTrigger  `json:"trigger"`
	Phase        entity.InferenceIngestionProcessingRunPhase    `json:"phase"`
	Outcome      *entity.InferenceIngestionProcessingRunOutcome `json:"outcome"`
	OutcomeRank  int                                            `json:"outcomeRank"`
	ExecutionID  string                                         `json:"executionId"`
	ModelID      string                                         `json:"modelId"`
	ModelName    string                                         `json:"modelName"`
	ModelVersion string                                         `json:"modelVersion"`
}

// GetStudyLatestModelResults returns the latest completed result per model for
// one study in the authenticated tenant, joined with registrations and runs.
// With ?phases=all it returns one result per model and procedure phase, each
// with runPhase and phasePlan; without it, the diagnostic results only.
func (controller *InferenceQueryController) GetStudyLatestModelResults(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenantID, ok := worklistTenantID(r)
	if !ok {
		writeViewerResultsError(w, apiError.UnauthorizedAccess)
		return
	}
	results, err := controller.InferenceQueryServiceInterface.GetStudyLatestModelResults(r.Context(), serviceTypes.GetStudyLatestModelResults{
		TenantID:         tenantID,
		StudyInstanceUID: chi.URLParam(r, "studyInstanceUID"),
		Modality:         r.URL.Query().Get("modality"),
		Label:            r.URL.Query().Get("label"),
		Phases:           r.URL.Query().Get("phases"),
	})
	if err != nil {
		writeViewerResultsError(w, err.Error())
		return
	}
	access, accessErr := modelAccessFilter(r)
	if accessErr != "" {
		writeModelAccessError(w, accessErr)
		return
	}
	writeWorklistQuerySuccess(w, "Successfully retrieved latest study model results.", filterLatestResults(access, results))
}

// GetProcessingRunExecutionReport re-renders the HTML report of one completed
// execution in the authenticated tenant.
func (controller *InferenceQueryController) GetProcessingRunExecutionReport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenantID, ok := worklistTenantID(r)
	if !ok {
		writeViewerResultsError(w, apiError.UnauthorizedAccess)
		return
	}
	allowModel, accessErr := resultModelFilter(r)
	if accessErr != "" {
		writeModelAccessError(w, accessErr)
		return
	}
	report, err := controller.InferenceQueryServiceInterface.GetProcessingRunExecutionReport(r.Context(), serviceTypes.GetProcessingRunExecutionReport{
		TenantID: tenantID, RunID: chi.URLParam(r, "runId"), ExecutionID: chi.URLParam(r, "executionId"),
		Language: r.URL.Query().Get("language"), AllowModel: allowModel,
	})
	if err != nil {
		writeViewerResultsError(w, err.Error())
		return
	}
	writeWorklistQuerySuccess(w, "Successfully rendered model report.", report)
}

// GetStudyJobReport re-renders the HTML report of a legacy study-service job
// (no run/execution IDs) that belongs to the study and tenant.
func (controller *InferenceQueryController) GetStudyJobReport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenantID, ok := worklistTenantID(r)
	if !ok {
		writeViewerResultsError(w, apiError.UnauthorizedAccess)
		return
	}
	allowModel, accessErr := resultModelFilter(r)
	if accessErr != "" {
		writeModelAccessError(w, accessErr)
		return
	}
	report, err := controller.InferenceQueryServiceInterface.GetStudyJobReport(r.Context(), serviceTypes.GetStudyJobReport{
		TenantID:          tenantID,
		StudyInstanceUID:  chi.URLParam(r, "studyInstanceUID"),
		StudyServiceJobID: chi.URLParam(r, "studyServiceJobId"),
		Language:          r.URL.Query().Get("language"),
		AllowModel:        allowModel,
	})
	if err != nil {
		writeViewerResultsError(w, err.Error())
		return
	}
	writeWorklistQuerySuccess(w, "Successfully rendered model report.", report)
}

// GetStudyJobResult returns the stored result JSON of one completed
// study-service job (no run/execution IDs) that belongs to the study and tenant.
func (controller *InferenceQueryController) GetStudyJobResult(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenantID, ok := worklistTenantID(r)
	if !ok {
		writeViewerResultsError(w, apiError.UnauthorizedAccess)
		return
	}
	allowModel, accessErr := resultModelFilter(r)
	if accessErr != "" {
		writeModelAccessError(w, accessErr)
		return
	}
	result, err := controller.InferenceQueryServiceInterface.GetStudyJobResult(r.Context(), serviceTypes.GetStudyJobResult{
		TenantID:          tenantID,
		StudyInstanceUID:  chi.URLParam(r, "studyInstanceUID"),
		StudyServiceJobID: chi.URLParam(r, "studyServiceJobId"),
		AllowModel:        allowModel,
	})
	if err != nil {
		writeViewerResultsError(w, err.Error())
		return
	}
	writeWorklistQuerySuccess(w, "Successfully retrieved the stored model result.", result)
}

// RunStudyModel creates a single-model VIEWER_REQUEST run for any
// authenticated tenant user, reserving quota like interactive predict.
func (controller *InferenceCommandController) RunStudyModel(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := worklistTenantID(r)
	userID, userOK := r.Context().Value(iamTypes.UserIDCtx).(string)
	if !ok || !userOK || strings.TrimSpace(userID) == "" {
		writeViewerResultsError(w, apiError.UnauthorizedAccess)
		return
	}

	var request ViewerModelRunRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, viewerModelRunMaxBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		writeViewerResultsError(w, apiError.InvalidPayload)
		return
	}

	if !viewerRunOrigins[request.Origin] {
		writeViewerResultsError(w, apiError.InvalidPayload)
		return
	}
	runPhase := strings.TrimSpace(request.RunPhase)
	if request.RunPhase != "" && (!serviceTypes.ValidRunPhaseToken(runPhase) || len(request.SeriesInstanceUIDs) == 0) {
		writeViewerResultsError(w, apiError.InvalidPayload)
		return
	}

	if code := authorizeModelRef(r, controller.ModelArtifacts, tenantID, chi.URLParam(r, "modelId")); code != "" {
		writeModelAccessError(w, code)
		return
	}
	origin := checkedViewerOrigin(r.Context(), controller.ViewerUploads, tenantID, chi.URLParam(r, "studyInstanceUID"), request.Origin)

	result, err := controller.InferenceCommandServiceInterface.CreateViewerModelRun(r.Context(), serviceTypes.CreateViewerModelRun{
		TenantID:           tenantID,
		UserID:             userID,
		StudyInstanceUID:   chi.URLParam(r, "studyInstanceUID"),
		ModelRef:           chi.URLParam(r, "modelId"),
		SeriesInstanceUIDs: request.SeriesInstanceUIDs,
		Modality:           request.Modality,
		RunPhase:           runPhase,
		Origin:             origin,
	})
	if err != nil {
		if writeModelRetiredError(w, err) {
			return
		}
		if writeInferenceQuotaError(w, err) {
			return
		}
		var phaseRequired *serviceTypes.RunPhaseRequiredError
		if errors.As(err, &phaseRequired) {
			// The phases to choose from: the viewer asks and sends the
			// request again with runPhase.
			phases := phaseRequired.Phases
			refusal := viewmodels.HTTPResponseVM{
				Status: http.StatusBadRequest, Success: false, ErrorCode: apiError.PhaseRequired,
				Message: "The procedure phase of the selected series is required.",
				Data:    map[string]interface{}{"phases": phases},
			}
			refusal.JSON(w)
			return
		}
		var notEnough *serviceTypes.NotEnoughSeriesStoredError
		if errors.As(err, &notEnough) {
			// The two numbers: the viewer words the refusal with them.
			refusal := viewmodels.HTTPResponseVM{
				Status: http.StatusConflict, Success: false, ErrorCode: apiError.NotEnoughSeriesStored,
				Message: fmt.Sprintf("The exam is not complete: the model needs %d stored series and %d are stored.", notEnough.Needed, notEnough.Stored),
				Data:    map[string]interface{}{"needed": notEnough.Needed, "stored": notEnough.Stored},
			}
			refusal.JSON(w)
			return
		}
		writeViewerResultsError(w, err.Error())
		return
	}

	response := viewmodels.HTTPResponseVM{
		Status:  http.StatusCreated,
		Success: true,
		Message: "Successfully created viewer model run.",
		Data: &ViewerModelRunResponse{
			RunID:        result.Run.ID,
			RunNumber:    result.Run.RunNumber,
			Trigger:      result.Run.RunTrigger,
			Phase:        result.Run.Phase,
			Outcome:      result.Run.Outcome,
			OutcomeRank:  entity.ProcessingRunOutcomeRank(result.Run.Phase, result.Run.Outcome),
			ExecutionID:  result.Execution.ID,
			ModelID:      result.ModelID,
			ModelName:    result.ModelName,
			ModelVersion: result.ModelVersion,
		},
	}
	response.JSON(w)
}

func writeViewerResultsError(w http.ResponseWriter, serviceError string) {
	status := http.StatusInternalServerError
	message := "Please contact technical support."
	errorCode := serviceError

	switch serviceError {
	case apiError.InvalidPayload, apiError.InvalidRequestPayload:
		status, message, errorCode = http.StatusBadRequest, "Invalid request.", apiError.InvalidPayload
	case apiError.UnauthorizedAccess:
		status, message = http.StatusUnauthorized, "Authentication is required."
	case apiError.ForbiddenAccess:
		status, message = http.StatusForbidden, "Access is forbidden."
	case apiError.MissingRecord:
		status, message = http.StatusNotFound, "Not found."
	case apiError.ReportNotAvailable:
		status, message = http.StatusNotFound, "This model cannot render a report for this result."
	case apiError.InferenceExecutionResultNotAvailable:
		status, message = http.StatusConflict, "This result is not completed."
	case apiError.RunCannotBeChosen:
		status, message = http.StatusConflict, "This run cannot be chosen as the best result."
	case apiError.RunAlreadyActive:
		status, message = http.StatusConflict, "This model is already queued or running for this study."
	case apiError.StudyNotAvailableLocally, apiError.StudyStillBeingRetrieved, apiError.StudyStillBeingUploaded,
		apiError.StudyNotCompleteLocally, apiError.StudyCannotBeVerified:
		status, message = http.StatusConflict, serviceTypes.ExamRefusalMessage(serviceError)
	case apiError.InferenceExecutionResultInvalid:
		status, message = http.StatusUnprocessableEntity, "The completed model result is unavailable."
	case apiError.ReportRenderRejected:
		status, message = http.StatusUnprocessableEntity, "The model could not render a report from this result."
	case apiError.ReportRenderFailed:
		status, message = http.StatusBadGateway, "Report rendering failed."
	case apiError.InferenceResultServiceUnavailable, apiError.HystrixTimeout:
		status, message, errorCode = http.StatusServiceUnavailable, "Model results are temporarily unavailable.", apiError.InferenceResultServiceUnavailable
	case apiError.PhasesUnavailable:
		status, message = http.StatusServiceUnavailable, "The procedure phases of this model cannot be read: run it without selecting series, or try again later."
	case apiError.InferenceModelUnavailable:
		status, message = http.StatusServiceUnavailable, "The model is temporarily unavailable."
	case apiError.InferenceQuotaUnavailable:
		status, message = http.StatusServiceUnavailable, "Inference quota enforcement is temporarily unavailable."
	case apiError.DatabaseError, apiError.FirestoreError:
		message = "Database error."
	default:
		errorCode = apiError.ServerError
	}

	response := viewmodels.HTTPResponseVM{Status: status, Success: false, Message: message, ErrorCode: errorCode}
	response.JSON(w)
}
