package rest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	apiError "api-pacs/internal/errors"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const runPhaseSuggestionMaxBodyBytes = 256 << 10

// RunPhaseSuggester lists the procedure phases a model's run can be declared
// with and suggests one for a list of series.
type RunPhaseSuggester interface {
	SuggestViewerRunPhase(ctx context.Context, data serviceTypes.SuggestViewerRunPhase) (serviceTypes.ViewerRunPhaseSuggestion, error)
}

// RunPhaseSuggestionRequest is the body of POST .../models/{modelId}/phase-advice.
type RunPhaseSuggestionRequest struct {
	SeriesInstanceUIDs []string `json:"seriesInstanceUIDs"`
	Modality           string   `json:"modality"`
}

// SuggestRunPhase answers the series picker: which procedure phases the user
// can declare for a run of this model, and which one the ticked series look
// like. It starts nothing.
func (controller *InferenceCommandController) SuggestRunPhase(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenantID, ok := worklistTenantID(r)
	if !ok {
		writeViewerResultsError(w, apiError.UnauthorizedAccess)
		return
	}
	modelRef := chi.URLParam(r, "modelId")
	if code := authorizeModelRef(r, controller.ModelArtifacts, tenantID, modelRef); code != "" {
		writeModelAccessError(w, code)
		return
	}
	allowModel, accessErr := resultModelFilter(r)
	if accessErr != "" {
		writeModelAccessError(w, accessErr)
		return
	}
	var request RunPhaseSuggestionRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, runPhaseSuggestionMaxBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		writeViewerResultsError(w, apiError.InvalidPayload)
		return
	} else if err == nil {
		// One JSON value, nothing after it.
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			writeViewerResultsError(w, apiError.InvalidPayload)
			return
		}
	}
	if controller.RunPhaseSuggestions == nil {
		writeViewerResultsError(w, apiError.InferenceModelUnavailable)
		return
	}
	suggestion, err := controller.RunPhaseSuggestions.SuggestViewerRunPhase(r.Context(), serviceTypes.SuggestViewerRunPhase{
		TenantID:           tenantID,
		StudyInstanceUID:   chi.URLParam(r, "studyInstanceUID"),
		ModelRef:           modelRef,
		Modality:           request.Modality,
		SeriesInstanceUIDs: request.SeriesInstanceUIDs,
		AllowModel:         allowModel,
	})
	if err != nil {
		writeViewerResultsError(w, err.Error())
		return
	}
	writeWorklistQuerySuccess(w, "Procedure phases of the model.", suggestion)
}
