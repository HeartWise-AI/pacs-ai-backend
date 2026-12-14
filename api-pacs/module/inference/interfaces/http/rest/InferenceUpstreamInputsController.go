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
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const deriveInputsMaxBodyBytes = 16 << 10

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
	decoder := json.NewDecoder(io.LimitReader(r.Body, deriveInputsMaxBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		writeViewerResultsError(w, apiError.InvalidPayload)
		return
	}
	runs := map[string]string{}
	for role, jobID := range request.UpstreamRuns {
		if role = strings.TrimSpace(role); role != "" && strings.TrimSpace(jobID) != "" && len(runs) < 8 {
			runs[role] = strings.TrimSpace(jobID)
		}
	}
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
