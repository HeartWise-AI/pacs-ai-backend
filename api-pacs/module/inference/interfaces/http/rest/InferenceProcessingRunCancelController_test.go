package rest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type cancelRunCommandService struct {
	application.InferenceCommandServiceInterface
	inputs []serviceTypes.CancelProcessingRun
	result serviceTypes.ProcessingRunDetail
	err    error
}

func (service *cancelRunCommandService) CancelProcessingRun(_ context.Context, data serviceTypes.CancelProcessingRun) (serviceTypes.ProcessingRunDetail, error) {
	service.inputs = append(service.inputs, data)
	return service.result, service.err
}

func cancelRunRequest(runID string, identity map[interface{}]interface{}) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/inference/processing/runs/"+runID+"/cancel", nil)
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("runId", runID)
	ctx := context.WithValue(request.Context(), chi.RouteCtxKey, routeContext)
	for key, value := range identity {
		ctx = context.WithValue(ctx, key, value)
	}
	return request.WithContext(accessctx.WithAccess(ctx, accessEntity.ForRole("ADMIN", nil)))
}

func cancelRunIdentity() map[interface{}]interface{} {
	return map[interface{}]interface{}{iamTypes.TenantIDCtx: "tenant-a", iamTypes.UserIDCtx: "user-a"}
}

func decodeCancelRunResponse(t *testing.T, recorder *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	return body
}

func TestCancelProcessingRunReturnsTheRunDetailForTheAuthenticatedTenantAndUser(t *testing.T) {
	outcome := entity.InferenceIngestionProcessingRunOutcomePartialSuccess
	cancelledAt := time.Date(2026, time.November, 16, 10, 0, 0, 0, time.UTC)
	message := "Cancelled by user"
	service := &cancelRunCommandService{result: serviceTypes.ProcessingRunDetail{
		ProcessingRunSummary: serviceTypes.ProcessingRunSummary{
			RunID: "run-1", StudyInstanceUID: "1.2.3", RunNumber: 1,
			Trigger: entity.InferenceIngestionProcessingRunTriggerAuto,
			Phase:   entity.InferenceIngestionProcessingRunPhaseTerminal, Outcome: &outcome,
			AttentionReasons:    entity.InferenceIngestionProcessingRunAttentionReasons{},
			ProcessingRunCounts: serviceTypes.ProcessingRunCounts{Expected: 2, Completed: 1, Cancelled: 1},
		},
		Executions: []serviceTypes.ProcessingRunExecutionSummary{
			{ExecutionID: "execution-a", ModelName: "ModelA", Status: entity.InferenceIngestionProcessingJobStatusCompleted},
			{ExecutionID: "execution-b", ModelName: "ModelB", Status: entity.InferenceIngestionProcessingJobStatusCancelled, ErrorMessage: &message},
		},
		CancelledAt: &cancelledAt,
	}}
	controller := InferenceCommandController{InferenceCommandServiceInterface: service}
	recorder := httptest.NewRecorder()

	controller.CancelProcessingRun(recorder, cancelRunRequest("run-1", cancelRunIdentity()))

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	require.Equal(t, []serviceTypes.CancelProcessingRun{{TenantID: "tenant-a", RunID: "run-1", UserID: "user-a"}}, service.inputs)
	body := decodeCancelRunResponse(t, recorder)
	require.Equal(t, true, body["success"])
	data := body["data"].(map[string]interface{})
	require.Equal(t, "run-1", data["runId"])
	require.Equal(t, "TERMINAL", data["phase"])
	require.Equal(t, "PARTIAL_SUCCESS", data["outcome"])
	require.Equal(t, float64(1), data["cancelledModels"])
	require.Equal(t, float64(1), data["completedModels"])
	require.Equal(t, false, data["cancellable"])
	require.Equal(t, "2026-11-16T10:00:00Z", data["cancelledAt"])
	require.NotContains(t, data, "waitingReason")
	executions := data["executions"].([]interface{})
	require.Equal(t, "cancelled", executions[1].(map[string]interface{})["status"])
	// The user who cancelled and the tenant are never echoed.
	require.NotContains(t, recorder.Body.String(), "user-a")
	require.NotContains(t, recorder.Body.String(), "tenant-a")
}

func TestCancelProcessingRunRequiresTenantAndUser(t *testing.T) {
	for name, identity := range map[string]map[interface{}]interface{}{
		"no identity": {},
		"no user":     {iamTypes.TenantIDCtx: "tenant-a"},
		"blank user":  {iamTypes.TenantIDCtx: "tenant-a", iamTypes.UserIDCtx: "  "},
		"no tenant":   {iamTypes.UserIDCtx: "user-a"},
	} {
		t.Run(name, func(t *testing.T) {
			service := &cancelRunCommandService{}
			controller := InferenceCommandController{InferenceCommandServiceInterface: service}
			recorder := httptest.NewRecorder()

			controller.CancelProcessingRun(recorder, cancelRunRequest("run-1", identity))

			require.Equal(t, http.StatusUnauthorized, recorder.Code)
			require.Empty(t, service.inputs)
		})
	}
}

func TestCancelProcessingRunMapsErrors(t *testing.T) {
	for _, test := range []struct {
		serviceError string
		status       int
		errorCode    string
	}{
		// Unknown run and a run of another tenant are the same answer.
		{apiError.MissingRecord, http.StatusNotFound, apiError.MissingRecord},
		{apiError.ProcessingRunNotCancellable, http.StatusConflict, apiError.ProcessingRunNotCancellable},
		{apiError.InvalidPayload, http.StatusBadRequest, apiError.InvalidPayload},
		{apiError.HystrixTimeout, http.StatusServiceUnavailable, apiError.HystrixTimeout},
		{apiError.ForbiddenAccess, http.StatusForbidden, apiError.ForbiddenAccess},
		{apiError.AccessUnavailable, http.StatusServiceUnavailable, apiError.AccessUnavailable},
		{apiError.DatabaseError, http.StatusInternalServerError, apiError.DatabaseError},
	} {
		t.Run(test.serviceError, func(t *testing.T) {
			service := &cancelRunCommandService{err: errors.New(test.serviceError)}
			controller := InferenceCommandController{InferenceCommandServiceInterface: service}
			recorder := httptest.NewRecorder()

			controller.CancelProcessingRun(recorder, cancelRunRequest("run-9", cancelRunIdentity()))

			require.Equal(t, test.status, recorder.Code)
			body := decodeCancelRunResponse(t, recorder)
			require.Equal(t, false, body["success"])
			require.Equal(t, test.errorCode, body["errorCode"])
			require.NotContains(t, recorder.Body.String(), "runId")
		})
	}
}

// The remaining models may only wait behind a busy model: the message must not
// say that they compute.
func TestCancelProcessingRunConflictDoesNotClaimTheModelsCompute(t *testing.T) {
	controller := InferenceCommandController{InferenceCommandServiceInterface: &cancelRunCommandService{err: errors.New(apiError.ProcessingRunNotCancellable)}}
	recorder := httptest.NewRecorder()

	controller.CancelProcessingRun(recorder, cancelRunRequest("run-9", cancelRunIdentity()))

	message := decodeCancelRunResponse(t, recorder)["message"]
	require.Equal(t, "The remaining models of this run were already sent for processing and can no longer be cancelled.", message)
}

func TestCancelProcessingRunOfAnEndedRunDoesNotClaimACancellation(t *testing.T) {
	ended := serviceTypes.ProcessingRunDetail{ProcessingRunSummary: serviceTypes.ProcessingRunSummary{
		RunID: "run-1", Phase: entity.InferenceIngestionProcessingRunPhaseTerminal,
		ProcessingRunCounts: serviceTypes.ProcessingRunCounts{Expected: 1, Completed: 1},
	}}
	controller := InferenceCommandController{InferenceCommandServiceInterface: &cancelRunCommandService{result: ended}}
	recorder := httptest.NewRecorder()

	controller.CancelProcessingRun(recorder, cancelRunRequest("run-1", cancelRunIdentity()))

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "The processing run has already ended.", decodeCancelRunResponse(t, recorder)["message"])
}

// The answer follows the run detail: the models the role hides are left out,
// also when the run had already ended.
func TestCancelProcessingRunFollowsTheModelAccessOfTheRunDetail(t *testing.T) {
	t.Setenv("PACS_RESEARCH_MODEL_IDS", "ResearchModel")
	result := serviceTypes.ProcessingRunDetail{
		ProcessingRunSummary: serviceTypes.ProcessingRunSummary{RunID: "run-1", Phase: entity.InferenceIngestionProcessingRunPhaseTerminal},
		Executions:           []serviceTypes.ProcessingRunExecutionSummary{{ModelName: "ModelA"}, {ModelName: "ResearchModel"}},
	}
	for role, shown := range map[string]int{"USER": 1, "ADMIN": 2} {
		service := &cancelRunCommandService{result: result}
		request := cancelRunRequest("run-1", cancelRunIdentity())
		request = request.WithContext(accessctx.WithAccess(request.Context(), accessEntity.ForRole(role, nil)))
		recorder := httptest.NewRecorder()

		(&InferenceCommandController{InferenceCommandServiceInterface: service}).CancelProcessingRun(recorder, request)

		require.Equal(t, http.StatusOK, recorder.Code, role)
		data := decodeCancelRunResponse(t, recorder)["data"].(map[string]interface{})
		require.Len(t, data["executions"], shown, role)
		if role == "USER" {
			require.NotContains(t, recorder.Body.String(), "ResearchModel")
			require.False(t, service.inputs[0].AllowModelName("ResearchModel"))
			require.False(t, service.inputs[0].AllowModel("ResearchModel"))
		} else {
			require.Nil(t, service.inputs[0].AllowModel)
		}
	}
}

func TestCancelProcessingRunNeedsTheAccessOfTheUser(t *testing.T) {
	service := &cancelRunCommandService{}
	request := httptest.NewRequest(http.MethodPost, "/v1/inference/processing/runs/run-1/cancel", nil)
	ctx := request.Context()
	for key, value := range cancelRunIdentity() {
		ctx = context.WithValue(ctx, key, value)
	}
	recorder := httptest.NewRecorder()
	(&InferenceCommandController{InferenceCommandServiceInterface: service}).CancelProcessingRun(recorder, request.WithContext(ctx))
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Empty(t, service.inputs)

	service.err = errors.New(apiError.ForbiddenAccess)
	recorder = httptest.NewRecorder()
	(&InferenceCommandController{InferenceCommandServiceInterface: service}).CancelProcessingRun(recorder, cancelRunRequest("run-1", cancelRunIdentity()))
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.Equal(t, "This model is not available to your role.", decodeCancelRunResponse(t, recorder)["message"])
}
