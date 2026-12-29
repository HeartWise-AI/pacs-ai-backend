package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/application"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type predictRefusingService struct {
	application.InferenceCommandServiceInterface
	err  error
	data serviceTypes.PredictInferenceModel
}

func (service *predictRefusingService) PredictInferenceModel(_ context.Context, _, _ string, _ *string, data serviceTypes.PredictInferenceModel) (dockerInferenceTypes.PredictResponse, error) {
	service.data = data
	return dockerInferenceTypes.PredictResponse{}, service.err
}

// A predict refused for an upstream run of another phase (post-PCI) answers
// 400 INFERENCE_INPUT_INVALID, the error the service returns for it: a client
// error, never a 5xx.
func TestPredictWithAnUpstreamRunOfAnotherPhaseAnswers400(t *testing.T) {
	service := &predictRefusingService{err: errors.New(apiError.InferenceInputInvalid)}
	controller := InferenceCommandController{InferenceCommandServiceInterface: service}
	body := `{"studyInstanceUID":"1.2.3","seriesInstanceUIDs":["1.2.3.1"],"additionalMetadata":{"upstreamRuns":{"jepa":"job-pci-2"}}}`
	recorder := httptest.NewRecorder()

	controller.PredictInferenceModel(recorder, viewerRequest(http.MethodPost, "/predict", body, map[string]string{"containerID": "container-a"}))

	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Body.String(), apiError.InferenceInputInvalid)
	require.Equal(t, map[string]interface{}{"jepa": "job-pci-2"}, service.data.AdditionalMetadata["upstreamRuns"])
}
