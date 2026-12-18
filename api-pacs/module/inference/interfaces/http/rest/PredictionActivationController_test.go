package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service"
)

type stubPredictionActivationLookup struct {
	view       service.PredictionActivationView
	activation entity.DeploymentActivation
	err        error
	tenantID   string
	runID      string
	regID      string
	actID      string
}

func (s *stubPredictionActivationLookup) LookupPredictionActivation(_ context.Context, tenantID, runID string) (service.PredictionActivationView, error) {
	s.tenantID, s.runID = tenantID, runID
	return s.view, s.err
}

func (s *stubPredictionActivationLookup) LookupDeploymentActivation(_ context.Context, tenantID, registrationID, activationID string) (entity.DeploymentActivation, error) {
	s.tenantID, s.regID, s.actID = tenantID, registrationID, activationID
	return s.activation, s.err
}

func TestGetPredictionActivationUsesAuthenticatedTenant(t *testing.T) {
	lookup := &stubPredictionActivationLookup{view: service.PredictionActivationView{
		RunID: "predict-1", Provenance: entity.ActivationProvenanceTrusted, ActivationID: "act-1",
	}}
	controller := &PredictionActivationController{Lookup: lookup}
	request := httptest.NewRequest(http.MethodGet, "/model/prediction-activation?runId=predict-1", nil)
	request = request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	recorder := httptest.NewRecorder()
	controller.GetPredictionActivation(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "tenant-a", lookup.tenantID)
	require.Equal(t, "predict-1", lookup.runID)
}

func TestGetPredictionActivationMissingIsNotFound(t *testing.T) {
	lookup := &stubPredictionActivationLookup{err: errors.New(apiError.MissingRecord)}
	controller := &PredictionActivationController{Lookup: lookup}
	request := httptest.NewRequest(http.MethodGet, "/model/prediction-activation?runId=missing", nil)
	request = request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	recorder := httptest.NewRecorder()
	controller.GetPredictionActivation(recorder, request)
	require.Equal(t, http.StatusNotFound, recorder.Code)
	require.NotContains(t, recorder.Body.String(), "tenant-b")
}

func TestGetDeploymentActivationInvalidIsBadRequest(t *testing.T) {
	lookup := &stubPredictionActivationLookup{err: errors.New(apiError.InvalidPayload)}
	controller := &PredictionActivationController{Lookup: lookup}
	request := httptest.NewRequest(http.MethodGet, "/model/reg-1/activations/", nil)
	request = request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("ID", "reg-1")
	routeCtx.URLParams.Add("activationID", "")
	request = request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routeCtx))
	recorder := httptest.NewRecorder()
	controller.GetDeploymentActivation(recorder, request)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
}

func TestGetDeploymentActivationSuccess(t *testing.T) {
	lookup := &stubPredictionActivationLookup{activation: entity.DeploymentActivation{
		ActivationID: "act-1", TenantID: "tenant-a", RegistrationID: "reg-1", ActivationSeq: 1,
	}}
	controller := &PredictionActivationController{Lookup: lookup}
	request := httptest.NewRequest(http.MethodGet, "/model/reg-1/activations/act-1", nil)
	request = request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("ID", "reg-1")
	routeCtx.URLParams.Add("activationID", "act-1")
	request = request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routeCtx))
	recorder := httptest.NewRecorder()
	controller.GetDeploymentActivation(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "reg-1", lookup.regID)
	require.Equal(t, "act-1", lookup.actID)
}
