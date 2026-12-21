package rest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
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
	adopted  []string
	err      error
}

func (fake *fakeWaker) Wake(_ context.Context, request service.WakeRequest) (service.WakeResult, error) {
	fake.requests = append(fake.requests, request)
	if fake.err != nil {
		return service.WakeResult{}, fake.err
	}
	return service.WakeResult{State: service.ModelStateWaking, ContainerID: "c-mg"}, nil
}

func (fake *fakeWaker) Adopt(_ context.Context, tenantID, userID, registrationID string) error {
	fake.adopted = append(fake.adopted, tenantID+"/"+userID+"/"+registrationID)
	return fake.err
}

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

func TestWakeInferenceModelReportsAModelGoingToSleep(t *testing.T) {
	controller := &InferenceCommandController{ModelWake: &fakeWaker{err: errors.New(apiError.ModelGoingToSleep)}, SleepingModels: sleepingMedGemma()}
	recorder := httptest.NewRecorder()
	controller.WakeInferenceModel(recorder, wakeRequest(t, "mg", accessEntity.ForRole(iamEntity.AdminRole, nil)))
	if body := decodeWake(t, recorder); recorder.Code != http.StatusConflict || body["errorCode"] != apiError.ModelGoingToSleep {
		t.Fatalf("expected a conflict, got %d %v", recorder.Code, body)
	}
}

// A model that left "running" after the list was read is not reported as
// running: Wake says where it is.
func TestWakeInferenceModelChecksThePowerOfAListedModel(t *testing.T) {
	for _, power := range []entity.ModelPower{entity.ModelPowerWaking, entity.ModelPowerIdleStopping, entity.ModelPowerUnavailable} {
		waker := &fakeWaker{err: errors.New(apiError.ModelGoingToSleep)}
		lister := fakeSleepingLister{running: []serviceTypes.GetInferenceAvailableModelResult{{RegistrationID: "mg", ContainerID: "c-mg", ModelID: "MedGemma_1.5", Power: power}}}
		controller := &InferenceCommandController{ModelWake: waker, SleepingModels: lister}
		recorder := httptest.NewRecorder()
		controller.WakeInferenceModel(recorder, wakeRequest(t, "mg", accessEntity.ForRole(iamEntity.AdminRole, nil)))
		if recorder.Code != http.StatusConflict || len(waker.requests) != 1 {
			t.Fatalf("%s: got %d %s", power, recorder.Code, recorder.Body.String())
		}
	}
}

func TestAutoSleepInferenceModel(t *testing.T) {
	for _, test := range []struct {
		err    error
		status int
	}{
		{nil, http.StatusOK}, {errors.New(apiError.MissingRecord), http.StatusNotFound},
		{errors.New(apiError.InferenceModelUnavailable), http.StatusConflict}, {errors.New(apiError.InferenceUpgradeUnavailable), http.StatusServiceUnavailable},
	} {
		waker := &fakeWaker{err: test.err}
		recorder := httptest.NewRecorder()
		(&InferenceCommandController{ModelWake: waker}).AutoSleepInferenceModel(recorder, wakeRequest(t, "mg", accessEntity.ForRole(iamEntity.AdminRole, nil)))
		if recorder.Code != test.status || !reflect.DeepEqual(waker.adopted, []string{"t1/u1/mg"}) {
			t.Fatalf("%v: got %d %v", test.err, recorder.Code, waker.adopted)
		}
	}
}

type powerListService struct {
	application.InferenceQueryServiceInterface
	fakeSleepingLister
}

func (fake powerListService) GetInferenceAvailableModels(ctx context.Context, tenantID string) ([]serviceTypes.GetInferenceAvailableModelResult, error) {
	models, err := fake.fakeSleepingLister.GetInferenceAvailableModels(ctx, tenantID)
	return slices.Clone(models), err // the controller fills in State
}

// The list carries the five power states; "state" keeps its three values.
func TestAvailableModelsListReportsPower(t *testing.T) {
	model := func(id, state string, power entity.ModelPower) serviceTypes.GetInferenceAvailableModelResult {
		return serviceTypes.GetInferenceAvailableModelResult{RegistrationID: id, ContainerID: "c-" + id, ModelID: id, State: state, Power: power}
	}
	lister := fakeSleepingLister{
		running: []serviceTypes.GetInferenceAvailableModelResult{model("run", "", entity.ModelPowerRunning), model("wake", "", entity.ModelPowerWaking),
			model("stopping", "", entity.ModelPowerIdleStopping), model("timedout", "", entity.ModelPowerUnavailable)},
		sleeping: []serviceTypes.GetInferenceAvailableModelResult{
			model("wake", "running", entity.ModelPowerWaking), // its container already runs: in both lists
			model("asleep", "sleeping", entity.ModelPowerSleeping),
			model("stopping", "running", entity.ModelPowerIdleStopping),
			model("timedout", "running", entity.ModelPowerUnavailable),
			model("paused", "sleeping", entity.ModelPowerUnavailable),
		},
	}
	controller := &InferenceQueryController{InferenceQueryServiceInterface: powerListService{fakeSleepingLister: lister}}
	list := func(query string) [][3]interface{} {
		request := httptest.NewRequest(http.MethodGet, "/v1/inference/models/available"+query, nil)
		ctx := context.WithValue(request.Context(), iamTypes.TenantIDCtx, "t1")
		recorder := httptest.NewRecorder()
		controller.GetInferenceAvailableModels(recorder, request.WithContext(accessctx.WithAccess(ctx, accessEntity.ForRole(iamEntity.AdminRole, nil))))
		var rows [][3]interface{}
		for _, item := range decodeWake(t, recorder)["data"].([]interface{}) {
			row := item.(map[string]interface{})
			rows = append(rows, [3]interface{}{row["registrationId"], row["state"], row["power"]})
		}
		return rows
	}
	want := [][3]interface{}{
		{"run", "running", "running"}, {"wake", "running", "waking"},
		{"stopping", "running", "idle_stopping"}, {"timedout", "running", "unavailable"},
		{"asleep", "sleeping", "sleeping"}, {"paused", "sleeping", "unavailable"},
	}
	if got := list("?includeSleeping=true"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	// Callers that do not ask for sleeping models get the list they always got.
	if got := list(""); !reflect.DeepEqual(got, [][3]interface{}{{"run", nil, nil}, {"wake", nil, nil}, {"stopping", nil, nil}, {"timedout", nil, nil}}) {
		t.Fatalf("got %v", got)
	}
}

// The refusal of a prediction keeps its answer now that the service gives it.
func TestPredictionsOnAModelGoingToSleepAnswer503(t *testing.T) {
	recorder := httptest.NewRecorder()
	writeManagedPredictError(recorder, errors.New(apiError.ModelGoingToSleep))
	if body := decodeWake(t, recorder); recorder.Code != http.StatusServiceUnavailable || body["errorCode"] != apiError.ModelGoingToSleep || body["message"] != modelGoingToSleepMessage {
		t.Fatalf("got %d %v", recorder.Code, body)
	}
}
