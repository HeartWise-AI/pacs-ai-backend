package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/application"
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

func TestStartAndStopAnswerConflictWhileAJobIsPausedForADeployment(t *testing.T) {
	tenants := []string{}
	for code, want := range map[string]int{
		apiError.InferenceIngestionJobPausedForDeploy: http.StatusConflict,
		apiError.MissingRecord:                        http.StatusNotFound,
		apiError.DatabaseError:                        http.StatusInternalServerError,
	} {
		controller := InferenceCommandController{InferenceCommandServiceInterface: refusingIngestionJobs{err: errors.New(code), tenants: &tenants}}
		for _, handler := range []http.HandlerFunc{controller.StartInferenceIngestionJob, controller.StopInferenceInferenceJob} {
			route := chi.NewRouteContext()
			route.URLParams.Add("ID", "job-1")
			request := authenticatedIngestionRequest(httptest.NewRequest(http.MethodPost, "/", nil))
			recorder := httptest.NewRecorder()
			handler(recorder, request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, route)))
			require.Equal(t, want, recorder.Code)
			require.Contains(t, recorder.Body.String(), code)
		}
	}
	require.Equal(t, []string{"tenant-a", "tenant-a", "tenant-a", "tenant-a", "tenant-a", "tenant-a"}, tenants, "the session tenant")
}
