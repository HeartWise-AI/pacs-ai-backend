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

// A prediction refused because its exam is not complete answers 409 with the
// code of the cause and a sentence that is true for it; an unexpected error
// never sends its text as a code.
func TestPredictRefusedOnAnExamThatIsNotCompleteSaysWhy(t *testing.T) {
	body := `{"studyInstanceUID":"1.2.3","seriesInstanceUIDs":["1.2.3.1"]}`
	answer := func(err error) *httptest.ResponseRecorder {
		controller := InferenceCommandController{InferenceCommandServiceInterface: &predictRefusingService{err: err}}
		recorder := httptest.NewRecorder()
		controller.PredictInferenceModel(recorder, viewerRequest(http.MethodPost, "/predict", body, map[string]string{"containerID": "container-a"}))
		return recorder
	}
	for _, code := range serviceTypes.ExamRefusalCodes {
		recorder := answer(errors.New(code))
		require.Equal(t, http.StatusConflict, recorder.Code, code)
		require.Contains(t, recorder.Body.String(), `"errorCode":"`+code+`"`)
		require.Contains(t, recorder.Body.String(), serviceTypes.ExamRefusalMessage(code))
	}
	for _, code := range []string{apiError.StudyStillBeingUploaded, apiError.StudyNotCompleteLocally, apiError.StudyCannotBeVerified} {
		require.NotContains(t, serviceTypes.ExamRefusalMessage(code), "retriev", "no retrieval from the PACS is said when none is moving")
	}

	recorder := answer(errors.New(`pq: relation "ingestion_candidates" does not exist`))
	require.Equal(t, http.StatusInternalServerError, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"errorCode":"`+apiError.ServerError+`"`)
	require.NotContains(t, recorder.Body.String(), "ingestion_candidates")
}
