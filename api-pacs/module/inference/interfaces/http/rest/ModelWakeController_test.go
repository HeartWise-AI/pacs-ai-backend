package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/inference/infrastructure/service"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type fakeSleepingLister struct {
	sleeping, running []serviceTypes.GetInferenceAvailableModelResult
}

func (fake fakeSleepingLister) GetInferenceSleepingModels(context.Context, string) ([]serviceTypes.GetInferenceAvailableModelResult, error) {
	return fake.sleeping, nil
}

func (fake fakeSleepingLister) GetInferenceAvailableModels(context.Context, string) ([]serviceTypes.GetInferenceAvailableModelResult, error) {
	return fake.running, nil
}

type fakeWaker struct {
	requests []service.WakeRequest
	err      error
}

func (fake *fakeWaker) Wake(_ context.Context, request service.WakeRequest) (service.WakeResult, error) {
	fake.requests = append(fake.requests, request)
	if fake.err != nil {
		return service.WakeResult{}, fake.err
	}
	return service.WakeResult{State: service.ModelStateWaking, ContainerID: "c-mg"}, nil
}

func (fake *fakeWaker) Begin(string) (func(), bool) { return func() {}, true }

func wakeRequest(t *testing.T, id string, access accessEntity.Access) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/inference/model/proxy/"+id+"/wake", nil)
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("ID", id)
	ctx := context.WithValue(request.Context(), chi.RouteCtxKey, routeContext)
	ctx = context.WithValue(ctx, iamTypes.TenantIDCtx, "t1")
	ctx = context.WithValue(ctx, iamTypes.UserIDCtx, "u1")
	return request.WithContext(accessctx.WithAccess(ctx, access))
}

func decodeWake(t *testing.T, recorder *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	body := map[string]interface{}{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	return body
}

func sleepingMedGemma() fakeSleepingLister {
	return fakeSleepingLister{sleeping: []serviceTypes.GetInferenceAvailableModelResult{
		{RegistrationID: "mg", ContainerID: "c-mg", ModelID: "MedGemma_1.5", State: service.ModelStateSleeping},
	}}
}

func TestWakeInferenceModelStartsAnAllowedSleepingModel(t *testing.T) {
	waker := &fakeWaker{}
	controller := &InferenceCommandController{ModelWake: waker, SleepingModels: sleepingMedGemma()}
	recorder := httptest.NewRecorder()
	controller.WakeInferenceModel(recorder, wakeRequest(t, "mg", accessEntity.ForRole(iamEntity.AdminRole, nil)))
	if recorder.Code != http.StatusOK || len(waker.requests) != 1 || waker.requests[0].ModelID != "MedGemma_1.5" || waker.requests[0].TenantID != "t1" {
		t.Fatalf("expected a wake, got %d %s %+v", recorder.Code, recorder.Body.String(), waker.requests)
	}
}

func TestWakeInferenceModelHidesModelsTheUserMayNotRun(t *testing.T) {
	waker := &fakeWaker{}
	controller := &InferenceCommandController{ModelWake: waker, SleepingModels: sleepingMedGemma()}
	recorder := httptest.NewRecorder()
	controller.WakeInferenceModel(recorder, wakeRequest(t, "mg", restrictedAccess("PanEcho")))
	if recorder.Code != http.StatusNotFound || len(waker.requests) != 0 {
		t.Fatalf("a model outside the user's access must not start: %d %+v", recorder.Code, waker.requests)
	}
}

func TestWakeInferenceModelReportsGPUCapacity(t *testing.T) {
	waker := &fakeWaker{err: &service.WakeCapacityError{RequiredMiB: 10240, AvailableMiB: 5000}}
	controller := &InferenceCommandController{ModelWake: waker, SleepingModels: sleepingMedGemma()}
	recorder := httptest.NewRecorder()
	controller.WakeInferenceModel(recorder, wakeRequest(t, "mg", accessEntity.ForRole(iamEntity.AdminRole, nil)))
	body := decodeWake(t, recorder)
	if recorder.Code != http.StatusConflict || body["errorCode"] != apiError.ModelWakeNoGPUCapacity {
		t.Fatalf("expected a capacity conflict, got %d %v", recorder.Code, body)
	}
	data, _ := body["data"].(map[string]interface{})
	if data["requiredMiB"] != float64(10240) || data["availableMiB"] != float64(5000) {
		t.Fatalf("capacity details missing: %v", data)
	}
}

func TestWakeInferenceModelReportsARunningModelWithoutStartingIt(t *testing.T) {
	waker := &fakeWaker{}
	lister := fakeSleepingLister{running: []serviceTypes.GetInferenceAvailableModelResult{{RegistrationID: "mg", ContainerID: "c-mg", ModelID: "MedGemma_1.5"}}}
	controller := &InferenceCommandController{ModelWake: waker, SleepingModels: lister}
	recorder := httptest.NewRecorder()
	controller.WakeInferenceModel(recorder, wakeRequest(t, "mg", accessEntity.ForRole(iamEntity.AdminRole, nil)))
	body := decodeWake(t, recorder)
	data, _ := body["data"].(map[string]interface{})
	if recorder.Code != http.StatusOK || data["state"] != service.ModelStateRunning || len(waker.requests) != 0 {
		t.Fatalf("expected running, got %d %v", recorder.Code, body)
	}
}
