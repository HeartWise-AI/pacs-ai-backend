package rest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	apiError "api-pacs/internal/errors"
	inferenceService "api-pacs/module/inference/infrastructure/service"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const (
	deriveInputsMaxBodyBytes   = 16 << 10
	deriveInputsMaxRoles       = 8
	deriveInputsMaxJobIDLength = 128
)

// UpstreamInputsPreviewer previews upstream-derived form values.
type UpstreamInputsPreviewer interface {
	DeriveUpstreamInputs(ctx context.Context, data serviceTypes.DeriveUpstreamInputs) (json.RawMessage, error)
}

// DeriveUpstreamInputsRequest names, per role, the run whose stored result
// the model should read (docs/upstream-model-inputs.md).
type DeriveUpstreamInputsRequest struct {
	UpstreamRuns map[string]string `json:"upstreamRuns"`
}

// DeriveUpstreamInputs answers the pre-inference form: the values the model
// would compute from the chosen runs of this study.
func (controller *InferenceCommandController) DeriveUpstreamInputs(w http.ResponseWriter, r *http.Request) {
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
	var request DeriveUpstreamInputsRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, deriveInputsMaxBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		writeViewerResultsError(w, apiError.InvalidPayload)
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) || len(request.UpstreamRuns) > deriveInputsMaxRoles {
		writeViewerResultsError(w, apiError.InvalidPayload)
		return
	}
	raw := make(map[string]interface{}, len(request.UpstreamRuns))
	for role, jobID := range request.UpstreamRuns {
		if len(strings.TrimSpace(jobID)) > deriveInputsMaxJobIDLength {
			writeViewerResultsError(w, apiError.InvalidPayload)
			return
		}
		raw[role] = jobID
	}
	// the same parsing as predict's additionalMetadata.upstreamRuns
	runs := inferenceService.UpstreamRunsFromMetadata(map[string]interface{}{inferenceService.UpstreamRunsMetadataKey: raw})
	if controller.UpstreamInputs == nil {
		writeViewerResultsError(w, apiError.InferenceModelUnavailable)
		return
	}
	data, err := controller.UpstreamInputs.DeriveUpstreamInputs(r.Context(), serviceTypes.DeriveUpstreamInputs{
		TenantID:         tenantID,
		StudyInstanceUID: chi.URLParam(r, "studyInstanceUID"),
		ModelRef:         modelRef,
		UpstreamRuns:     runs,
		AllowModel:       allowModel,
	})
	if err != nil {
		writeViewerResultsError(w, err.Error())
		return
	}
	writeWorklistQuerySuccess(w, "Derived the upstream inputs.", data)
}
