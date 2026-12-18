package rest

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service"
)

// PredictionActivationLookup resolves prediction-to-activation lineage.
type PredictionActivationLookup interface {
	LookupPredictionActivation(ctx context.Context, tenantID, runID string) (service.PredictionActivationView, error)
	LookupDeploymentActivation(ctx context.Context, tenantID, registrationID, activationID string) (entity.DeploymentActivation, error)
}

// PredictionActivationController serves authorized activation lineage reads.
type PredictionActivationController struct {
	Lookup PredictionActivationLookup
}

// GetPredictionActivation traces a clinical run to its deployment activation.
func (controller *PredictionActivationController) GetPredictionActivation(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := r.Context().Value(iamTypes.TenantIDCtx).(string)
	runID := r.URL.Query().Get("runId")
	if runID == "" {
		runID = r.URL.Query().Get("run_id")
	}
	if tenantID == "" || controller.Lookup == nil {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusServiceUnavailable, Success: false,
			Message: "Prediction activation lineage is unavailable.", ErrorCode: apiError.ServerError,
		}
		response.JSON(w)
		return
	}
	view, err := controller.Lookup.LookupPredictionActivation(r.Context(), tenantID, runID)
	if err != nil {
		writeActivationLookupError(w, err)
		return
	}
	response := viewmodels.HTTPResponseVM{
		Status: http.StatusOK, Success: true,
		Message: "Successfully retrieved prediction activation lineage.",
		Data:    view,
	}
	response.JSON(w)
}

// GetDeploymentActivation returns one activation for a registration.
func (controller *PredictionActivationController) GetDeploymentActivation(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := r.Context().Value(iamTypes.TenantIDCtx).(string)
	registrationID := chi.URLParam(r, "ID")
	activationID := chi.URLParam(r, "activationID")
	if tenantID == "" || controller.Lookup == nil {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusServiceUnavailable, Success: false,
			Message: "Prediction activation lineage is unavailable.", ErrorCode: apiError.ServerError,
		}
		response.JSON(w)
		return
	}
	activation, err := controller.Lookup.LookupDeploymentActivation(r.Context(), tenantID, registrationID, activationID)
	if err != nil {
		writeActivationLookupError(w, err)
		return
	}
	response := viewmodels.HTTPResponseVM{
		Status: http.StatusOK, Success: true,
		Message: "Successfully retrieved deployment activation.",
		Data:    activation,
	}
	response.JSON(w)
}

func writeActivationLookupError(w http.ResponseWriter, err error) {
	switch err.Error() {
	case apiError.InvalidPayload:
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusBadRequest, Success: false,
			Message: "Invalid prediction activation lookup.", ErrorCode: apiError.InvalidPayload,
		}
		response.JSON(w)
	case apiError.MissingRecord:
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusNotFound, Success: false,
			Message: "Activation not found.", ErrorCode: apiError.MissingRecord,
		}
		response.JSON(w)
	default:
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusServiceUnavailable, Success: false,
			Message: "Prediction activation lineage is temporarily unavailable.", ErrorCode: apiError.ServerError,
		}
		response.JSON(w)
	}
}
