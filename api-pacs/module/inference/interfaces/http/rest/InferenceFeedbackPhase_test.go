package rest

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/application"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type phaseRefusingFeedbackService struct {
	application.InferenceCommandServiceInterface
}

func (*phaseRefusingFeedbackService) UpdateModelFeedback(context.Context, serviceTypes.UpdateModelFeedback) error {
	return errors.New(apiError.FeedbackPhaseNotSupported)
}

// A vote on a post-PCI run answers 422 FEEDBACK_PHASE_NOT_SUPPORTED.
func TestUpdateModelFeedbackOnAPhaseJobAnswers422(t *testing.T) {
	controller := &InferenceCommandController{InferenceCommandServiceInterface: &phaseRefusingFeedbackService{}}
	body := bytes.NewBufferString(`{"inferenceModelId":"inference-model-a","modelId":"inference-model-a-1.0.0","feedbackType":"APPROVE","studyServiceJobId":"job-pci-2"}`)
	request := httptest.NewRequest(http.MethodPut, "/feedback/update", body)
	ctx := context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a")
	ctx = context.WithValue(ctx, iamTypes.UserIDCtx, "user-a")
	recorder := httptest.NewRecorder()

	controller.UpdateModelFeedback(recorder, request.WithContext(ctx))

	require.Equal(t, http.StatusUnprocessableEntity, recorder.Code)
	require.Contains(t, recorder.Body.String(), apiError.FeedbackPhaseNotSupported)
}
