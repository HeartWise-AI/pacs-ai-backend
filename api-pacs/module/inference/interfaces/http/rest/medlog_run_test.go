package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
)

type jobCapturingService struct {
	application.InferenceCommandServiceInterface
	job   string
	named bool
	calls int
}

func (service *jobCapturingService) PredictPreparedInferenceModel(
	ctx context.Context, _ string, _ string, _ dockerInferenceTypes.PredictRequest,
) (dockerInferenceTypes.PredictResponse, error) {
	service.calls++
	service.job, service.named = entity.StudyServiceJobFromContext(ctx)
	return dockerInferenceTypes.PredictResponse{Success: true}, nil
}

const gatewayBody = `{"tenantId":"tenant-a","containerRef":"echo-prime","request":{"outputMode":"JSON"}}`

func TestManagedInferenceGatewayPassesTheStudyServiceJobToTheLog(t *testing.T) {
	t.Setenv("STUDY_SERVICE_CALLBACK_TOKEN", "gateway-secret")
	service := &jobCapturingService{}
	controller := InferenceCommandController{InferenceCommandServiceInterface: service}

	request := managedInferenceRequest(gatewayBody, "gateway-secret")
	request.Header.Set(studyServiceJobHeader, "job-7")
	recorder := httptest.NewRecorder()
	controller.PredictPreparedInferenceModel(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.True(t, service.named)
	require.Equal(t, "job-7", service.job)

	recorder = httptest.NewRecorder()
	controller.PredictPreparedInferenceModel(recorder, managedInferenceRequest(gatewayBody, "gateway-secret"))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.False(t, service.named, "a call without the header names no job")
}

func TestManagedInferenceGatewayRejectsAMalformedStudyServiceJob(t *testing.T) {
	t.Setenv("STUDY_SERVICE_CALLBACK_TOKEN", "gateway-secret")
	service := &jobCapturingService{}
	controller := InferenceCommandController{InferenceCommandServiceInterface: service}
	request := managedInferenceRequest(gatewayBody, "gateway-secret")
	request.Header.Set(studyServiceJobHeader, "job 7; drop")
	recorder := httptest.NewRecorder()

	controller.PredictPreparedInferenceModel(recorder, request)

	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Zero(t, service.calls)
}

func TestDirectPredictResponseNamesTheLoggedRun(t *testing.T) {
	recorder := httptest.NewRecorder()
	writePredictResponse(recorder, dockerInferenceTypes.PredictResponse{
		Success: true, Data: map[string]interface{}{"html": "<p></p>"}, MedLogRunID: "predict-1",
	})
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, true, body["success"])
	require.Equal(t, "predict-1", body["medlogRunId"])
	require.Equal(t, "<p></p>", body["data"].(map[string]interface{})["html"])

	recorder = httptest.NewRecorder()
	writePredictResponse(recorder, dockerInferenceTypes.PredictResponse{Success: true})
	body = map[string]interface{}{}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	_, named := body["medlogRunId"]
	require.False(t, named, "an unlogged prediction names no run")
	require.NotNil(t, body["data"])
}

func TestModelResponseCannotSetTheLoggedRun(t *testing.T) {
	var response dockerInferenceTypes.PredictResponse
	require.NoError(t, json.Unmarshal([]byte(`{"success":true,"data":{},"MedLogRunID":"forged","medlogRunId":"forged"}`), &response))
	require.Empty(t, response.MedLogRunID)
}
