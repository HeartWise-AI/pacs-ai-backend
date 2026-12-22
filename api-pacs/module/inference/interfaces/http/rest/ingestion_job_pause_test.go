package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/application"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type refusingIngestionJobs struct {
	application.InferenceCommandServiceInterface
	err     error
	tenants *[]string
}

func (service refusingIngestionJobs) StartInferenceIngestionJob(_ context.Context, tenantID, _ string) error {
	*service.tenants = append(*service.tenants, tenantID)
	return service.err
}

func (service refusingIngestionJobs) StopInferenceIngestionJob(_ context.Context, tenantID, _ string) error {
	*service.tenants = append(*service.tenants, tenantID)
	return service.err
}

func (service refusingIngestionJobs) RemoveInferenceIngestionJob(_ context.Context, tenantID, _ string) error {
	*service.tenants = append(*service.tenants, tenantID)
	return service.err
}

func (service refusingIngestionJobs) UpdateInferenceIngestionJob(_ context.Context, data serviceTypes.UpdateInferenceIngestionJob) error {
	*service.tenants = append(*service.tenants, data.TenantID)
	return service.err
}

func TestUpdateOfAnotherTenantsJobIsNotFound(t *testing.T) {
	tenants := []string{}
	controller := InferenceCommandController{InferenceCommandServiceInterface: refusingIngestionJobs{err: errors.New(apiError.MissingRecord), tenants: &tenants}}
	route := chi.NewRouteContext()
	route.URLParams.Add("ID", "job-1")
	request := authenticatedIngestionRequest(httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"modalities":["US"],"stabilityMinutes":10}`)))
	recorder := httptest.NewRecorder()
	controller.UpdateInferenceIngestionJob(recorder, request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, route)))
	require.Equal(t, http.StatusNotFound, recorder.Code)
	require.Equal(t, []string{"tenant-a"}, tenants, "the session tenant")
}

func TestStartStopAndRemoveAnswerConflictWhileAJobIsPausedForADeployment(t *testing.T) {
	tenants := []string{}
	for code, want := range map[string]int{
		apiError.InferenceIngestionJobPausedForDeploy: http.StatusConflict,
		apiError.MissingRecord:                        http.StatusNotFound,
		apiError.DatabaseError:                        http.StatusInternalServerError,
	} {
		controller := InferenceCommandController{InferenceCommandServiceInterface: refusingIngestionJobs{err: errors.New(code), tenants: &tenants}}
		for _, handler := range []http.HandlerFunc{controller.StartInferenceIngestionJob, controller.StopInferenceInferenceJob, controller.RemoveInferenceIngestionJob} {
			route := chi.NewRouteContext()
			route.URLParams.Add("ID", "job-1")
			request := authenticatedIngestionRequest(httptest.NewRequest(http.MethodPost, "/", nil))
			recorder := httptest.NewRecorder()
			handler(recorder, request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, route)))
			require.Equal(t, want, recorder.Code)
			require.Contains(t, recorder.Body.String(), code)
		}
	}
	require.Len(t, tenants, 9)
	for _, tenant := range tenants {
		require.Equal(t, "tenant-a", tenant, "the session tenant")
	}
}
