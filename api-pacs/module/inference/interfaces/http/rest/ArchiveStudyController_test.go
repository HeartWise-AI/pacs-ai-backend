package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	inferenceService "api-pacs/module/inference/infrastructure/service"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type fakeArchiveService struct {
	list serviceTypes.ListPatientArchiveStudies
	run  serviceTypes.StartArchiveStudyRun
	err  error
}

func (f *fakeArchiveService) ListPatientArchiveStudies(_ context.Context, data serviceTypes.ListPatientArchiveStudies) (serviceTypes.PatientArchiveStudies, error) {
	f.list = data
	return serviceTypes.PatientArchiveStudies{Studies: []serviceTypes.ArchiveStudy{{StudyInstanceUID: "2.25.1", StudyDate: "20130102", Modalities: []string{"XA"}, Runnable: true}}}, f.err
}

func (f *fakeArchiveService) StartArchiveStudyRun(_ context.Context, data serviceTypes.StartArchiveStudyRun) (serviceTypes.CreateStudyProcessingRunResult, error) {
	f.run = data
	return serviceTypes.CreateStudyProcessingRunResult{
		Run:        entity.InferenceIngestionProcessingRun{ID: "run-1"},
		Executions: []entity.InferenceIngestionProcessingJob{{ModelName: "CoroModel"}},
	}, f.err
}

func archiveCall(handler http.HandlerFunc, body string, signedIn bool) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	if signedIn {
		ctx := context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a")
		request = request.WithContext(context.WithValue(ctx, iamTypes.UserIDCtx, "user-a"))
	}
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	return recorder
}

func TestArchiveRoutesActForTheUserOfTheContext(t *testing.T) {
	service := &fakeArchiveService{}
	controller := &ArchiveStudyController{Service: service}

	listed := archiveCall(controller.ListStudies, `{"patientId":"9990002"}`, true)
	require.Equal(t, http.StatusOK, listed.Code)
	require.Equal(t, "no-store", listed.Header().Get("Cache-Control"))
	require.Contains(t, listed.Body.String(), `"studyInstanceUid":"2.25.1"`)
	require.NotContains(t, listed.Body.String(), "9990002")
	require.Equal(t, serviceTypes.ListPatientArchiveStudies{TenantID: "tenant-a", PatientID: "9990002", UserID: "user-a"}, service.list)

	started := archiveCall(controller.RunStudy, `{"patientId":"9990002","studyInstanceUid":"2.25.1"}`, true)
	require.Equal(t, http.StatusCreated, started.Code)
	require.Contains(t, started.Body.String(), `"models":["CoroModel"]`)
	require.Equal(t, serviceTypes.StartArchiveStudyRun{TenantID: "tenant-a", PatientID: "9990002", StudyInstanceUID: "2.25.1", UserID: "user-a"}, service.run)

	require.Equal(t, http.StatusUnauthorized, archiveCall(controller.ListStudies, `{"patientId":"9990002"}`, false).Code)
	require.Equal(t, http.StatusUnauthorized, archiveCall(controller.RunStudy, `{}`, false).Code)
}

func TestArchiveRoutesRefuseAnotherBody(t *testing.T) {
	controller := &ArchiveStudyController{Service: &fakeArchiveService{}}
	for _, body := range []string{``, `[]`, `{"patientId":"9990002","tenantId":"tenant-b"}`, `{"patientId":"9990002"}{}`, `{"patientId":"` + strings.Repeat("9", archiveMaxBodyBytes) + `"}`} {
		require.Equal(t, http.StatusBadRequest, archiveCall(controller.ListStudies, body, true).Code)
		require.Equal(t, http.StatusBadRequest, archiveCall(controller.RunStudy, body, true).Code)
	}
}

func TestArchiveErrorsSayWhatHappened(t *testing.T) {
	for want, err := range map[string]error{
		`400 "error":"invalid_request"`: errors.New(apiError.InvalidPayload),
		`404 "error":"not_found"`:       errors.New(apiError.MissingRecord),
		`409 "error":"run_active"`:      errors.New(apiError.DuplicateRecord),
		`409 "error":"already_run"`:     inferenceService.ErrArchiveStudyAlreadyRun,
		`503 "error":"unavailable"`:     inferenceService.ErrArchiveSearchFailed,
		`503 "error":"not_configured"`:  errors.New(apiError.MissingConfiguration),
		`429 INFERENCE`:                 &apiError.InferenceQuotaLimitError{ErrorCode: apiError.InferenceConcurrencyExceeded},
	} {
		recorder := archiveCall((&ArchiveStudyController{Service: &fakeArchiveService{err: err}}).RunStudy, `{"patientId":"9990002","studyInstanceUid":"2.25.1"}`, true)
		status, text, _ := strings.Cut(want, " ")
		require.Equal(t, status, strconv.Itoa(recorder.Code))
		require.Contains(t, recorder.Body.String(), text)
	}
}
