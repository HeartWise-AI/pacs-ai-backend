package rest

import (
	"context"
	"errors"
	"net/http"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/service"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"

	"github.com/go-chi/chi/v5"
)

// ModelWaker starts sleeping models and tracks predictions for auto-sleep.
type ModelWaker interface {
	Wake(ctx context.Context, request service.WakeRequest) (service.WakeResult, error)
	Begin(ref string) (end func(), ok bool)
}

// SleepingModelLister lists registered models that are not running.
type SleepingModelLister interface {
	GetInferenceSleepingModels(ctx context.Context, tenantID string) ([]serviceTypes.GetInferenceAvailableModelResult, error)
	GetInferenceAvailableModels(ctx context.Context, tenantID string) ([]serviceTypes.GetInferenceAvailableModelResult, error)
}

// beginModelUse marks a prediction on a container for the auto-sleep clock.
// ok is false while auto-sleep is stopping that container.
func (controller *InferenceCommandController) beginModelUse(ref string) (end func(), ok bool) {
	if controller.ModelWake == nil {
		return func() {}, true
	}
	return controller.ModelWake.Begin(ref)
}

const modelGoingToSleepMessage = "The model is going to sleep. Start it again from the AI menu."

// WakeInferenceModel starts a sleeping model the user may run (POST
// /v1/inference/model/proxy/{ID}/wake, ID = registration id). The answer is
// the container state; the caller polls the available-models list until the
// model is running.
func (controller *InferenceCommandController) WakeInferenceModel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenantID, _ := r.Context().Value(iamTypes.TenantIDCtx).(string)
	userID, _ := r.Context().Value(iamTypes.UserIDCtx).(string)
	registrationID := chi.URLParam(r, "ID")
	if registrationID == "" || tenantID == "" {
		writeWakeError(w, http.StatusBadRequest, "Invalid model ID.", apiError.InvalidRequestPayload, nil)
		return
	}
	if controller.ModelWake == nil || controller.SleepingModels == nil {
		writeWakeError(w, http.StatusServiceUnavailable, "Starting models on request is not available.", apiError.InferenceUpgradeUnavailable, nil)
		return
	}
	access, accessErr := modelAccessFilter(r)
	if accessErr != "" {
		writeModelAccessError(w, accessErr)
		return
	}

	// The model must be one the user may see: the same list and gating as
	// the viewer's available models.
	var target *serviceTypes.GetInferenceAvailableModelResult
	sleeping, err := controller.SleepingModels.GetInferenceSleepingModels(r.Context(), tenantID)
	if err != nil {
		writeWakeError(w, http.StatusInternalServerError, "Please contact technical support.", err.Error(), nil)
		return
	}
	for _, model := range filterAvailableModels(access, sleeping) {
		if model.RegistrationID == registrationID {
			model := model
			target = &model
			break
		}
	}
	if target == nil {
		running, runningErr := controller.SleepingModels.GetInferenceAvailableModels(r.Context(), tenantID)
		if runningErr == nil {
			for _, model := range filterAvailableModels(access, running) {
				if model.RegistrationID == registrationID {
					response := viewmodels.HTTPResponseVM{Status: http.StatusOK, Success: true, Message: "The model is running.",
						Data: service.WakeResult{State: service.ModelStateRunning, ContainerID: model.ContainerID}}
					response.JSON(w)
					return
				}
			}
		}
		writeWakeError(w, http.StatusNotFound, "Model not found.", apiError.MissingRecord, nil)
		return
	}

	result, err := controller.ModelWake.Wake(r.Context(), service.WakeRequest{
		TenantID: tenantID, UserID: userID, RegistrationID: registrationID, ModelID: target.ModelID,
		ModelGPUMiB: target.GPUMemoryMiB,
	})
	if err != nil {
		var capacity *service.WakeCapacityError
		switch {
		case errors.As(err, &capacity):
			writeWakeError(w, http.StatusConflict, "No GPU has enough free memory to start this model now. Try again later.", apiError.ModelWakeNoGPUCapacity,
				map[string]int{"requiredMiB": capacity.RequiredMiB, "availableMiB": capacity.AvailableMiB})
		case err.Error() == apiError.ModelWakeRateLimited:
			writeWakeError(w, http.StatusTooManyRequests, "The model was just asked to start. Wait a moment.", apiError.ModelWakeRateLimited, nil)
		case err.Error() == apiError.MissingRecord:
			writeWakeError(w, http.StatusNotFound, "Model not found.", apiError.MissingRecord, nil)
		case err.Error() == apiError.InferenceUpgradeConflict:
			writeWakeError(w, http.StatusConflict, "A model deployment is in progress. Try again when it has finished.", apiError.InferenceUpgradeConflict, nil)
		case err.Error() == apiError.ModelGoingToSleep:
			writeWakeError(w, http.StatusConflict, "The model is going to sleep. Try again in a moment.", apiError.ModelGoingToSleep, nil)
		case err.Error() == apiError.InferenceModelUnavailable:
			writeWakeError(w, http.StatusConflict, "The model container cannot be started from the viewer. Ask an administrator.", apiError.InferenceModelUnavailable, nil)
		case err.Error() == apiError.InferenceUpgradeUnavailable:
			writeWakeError(w, http.StatusServiceUnavailable, "Model state is unavailable. Try again later.", apiError.InferenceUpgradeUnavailable, nil)
		default:
			writeWakeError(w, http.StatusInternalServerError, "The model could not be started.", apiError.DockerError, nil)
		}
		return
	}
	response := viewmodels.HTTPResponseVM{Status: http.StatusOK, Success: true, Message: "The model is starting.", Data: result}
	response.JSON(w)
}

func writeWakeError(w http.ResponseWriter, status int, message, code string, data interface{}) {
	response := viewmodels.HTTPResponseVM{Status: status, Success: false, Message: message, ErrorCode: code, Data: data}
	response.JSON(w)
}
