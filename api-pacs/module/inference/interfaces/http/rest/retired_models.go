package rest

import (
	"net/http"

	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/service"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// writeModelRetiredError answers a request for a retired model: 409
// MODEL_RETIRED, with the sentence to show and the model to use instead.
func writeModelRetiredError(w http.ResponseWriter, err error) bool {
	retired, ok := service.AsModelRetired(err)
	if !ok {
		return false
	}
	response := viewmodels.HTTPResponseVM{
		Status: http.StatusConflict, Success: false, ErrorCode: apiError.ModelRetired,
		Message: retired.Message(), Data: map[string]string{"replacedBy": retired.Replacement},
	}
	response.JSON(w)
	return true
}

// markRetiredModels drops the retired models, or marks them when included.
func markRetiredModels(models []serviceTypes.GetInferenceAvailableModelResult, include bool) []serviceTypes.GetInferenceAvailableModelResult {
	kept := make([]serviceTypes.GetInferenceAvailableModelResult, 0, len(models))
	for _, model := range models {
		if retired := service.RetiredModel(model.ModelName); retired != nil {
			if !include {
				continue
			}
			model.Retired, model.ReplacedBy = true, retired.Replacement
		}
		kept = append(kept, model)
	}
	return kept
}
