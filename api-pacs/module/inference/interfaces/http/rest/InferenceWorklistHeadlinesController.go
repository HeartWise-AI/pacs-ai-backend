package rest

import (
	"encoding/json"
	"io"
	"net/http"

	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// maximumWorklistHeadlinesBody holds 50 study UIDs of 64 characters.
const maximumWorklistHeadlinesBody = 16 << 10

// GetWorklistHeadlines returns the main result of each study of a page of the
// study list, for the studies and the models the signed-in user may see.
func (controller *InferenceQueryController) GetWorklistHeadlines(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenantID, ok := worklistTenantID(r)
	if !ok {
		writeViewerResultsError(w, apiError.UnauthorizedAccess)
		return
	}
	access, accessErr := modelAccessFilter(r)
	if accessErr != "" {
		writeModelAccessError(w, accessErr)
		return
	}
	var body struct {
		StudyInstanceUIDs []string `json:"studyInstanceUIDs"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maximumWorklistHeadlinesBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeViewerResultsError(w, apiError.InvalidPayload)
		return
	}
	headlines, err := controller.InferenceQueryServiceInterface.GetWorklistHeadlines(r.Context(), serviceTypes.GetWorklistHeadlines{
		TenantID: tenantID, StudyInstanceUIDs: body.StudyInstanceUIDs,
		Allowed: func(results serviceTypes.StudyLatestModelResults) serviceTypes.StudyLatestModelResults {
			return withoutResearchNames(access, filterLatestResults(access, results))
		},
	})
	if err != nil {
		writeViewerResultsError(w, err.Error())
		return
	}
	writeWorklistQuerySuccess(w, "Successfully retrieved worklist headlines.", headlines)
}

// withoutResearchNames also drops the research-only models the access does not
// allow by the name of the result. filterLatestResults keeps, for a user with
// every other model, a result without a known modelId; the study list asks no
// container for it, so it knows fewer of them than the latest results.
func withoutResearchNames(access accessEntity.Access, results serviceTypes.StudyLatestModelResults) serviceTypes.StudyLatestModelResults {
	if access.Unrestricted() {
		return results
	}
	kept := make([]serviceTypes.StudyLatestModelResult, 0, len(results.Results))
	for _, result := range results.Results {
		if access.AllowsModelName(result.ModelName) {
			kept = append(kept, result)
		}
	}
	results.Results = kept
	return results
}
