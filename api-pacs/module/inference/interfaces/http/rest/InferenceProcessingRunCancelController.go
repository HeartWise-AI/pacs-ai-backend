package rest

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// CancelProcessingRun cancels the models of one run of the authenticated
// tenant that were not sent for processing yet, and returns the run detail. A
// run whose study the user may not read is not found, as when reading it. A run
// that already ended, or was already cancelled, returns its current state.
func (controller *InferenceCommandController) CancelProcessingRun(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenantID, ok := worklistTenantID(r)
	userID, userOK := r.Context().Value(iamTypes.UserIDCtx).(string)
	if !ok || !userOK || strings.TrimSpace(userID) == "" {
		writeWorklistQueryError(w, apiError.UnauthorizedAccess)
		return
	}

	detail, err := controller.InferenceCommandServiceInterface.CancelProcessingRun(r.Context(), serviceTypes.CancelProcessingRun{
		TenantID: tenantID, RunID: chi.URLParam(r, "runId"), UserID: userID,
	})
	if err != nil {
		if err.Error() == apiError.ProcessingRunNotCancellable {
			response := viewmodels.HTTPResponseVM{
				Status: http.StatusConflict, Success: false, ErrorCode: apiError.ProcessingRunNotCancellable,
				Message: "The remaining models of this run were already sent for processing and can no longer be cancelled.",
			}
			response.JSON(w)
			return
		}
		writeWorklistQueryError(w, err.Error())
		return
	}

	message := "Successfully cancelled the waiting models of the processing run."
	if detail.Cancelled == 0 {
		message = "The processing run has already ended."
	}
	writeWorklistQuerySuccess(w, message, detail)
}
