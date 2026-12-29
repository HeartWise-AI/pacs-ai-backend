package application

import (
	"context"

	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// RunPhaseSuggestionProviderInterface asks study-service which procedure
// phases a model's run can be declared with, and which one a list of series
// looks like.
type RunPhaseSuggestionProviderInterface interface {
	// SuggestRunPhase returns found=false when study-service has no such
	// route (it predates declared phases) or knows no phase for the model.
	SuggestRunPhase(
		ctx context.Context,
		tenantID, studyInstanceUID string,
		request serviceTypes.StudyServicePhaseSuggestionRequest,
	) (serviceTypes.StudyServicePhaseSuggestion, bool, error)
}
