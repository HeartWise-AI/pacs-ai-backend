package rest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const testControllerCohortID = "00000000-0000-4000-8000-000000000001"

type researchCohortServiceFake struct {
	creates  []serviceTypes.CreateResearchCohort
	actors   []serviceTypes.ResearchCohortActor
	requests []serviceTypes.ResearchCohortRequest
	exports  []serviceTypes.ExportResearchCohort
	err      error
	body     string
}

func (fake *researchCohortServiceFake) CreateResearchCohort(_ context.Context, data serviceTypes.CreateResearchCohort) (serviceTypes.ResearchCohort, error) {
	fake.creates = append(fake.creates, data)
	return serviceTypes.ResearchCohort{ID: testControllerCohortID, Name: data.Name, Kind: "studies", StudyCount: len(data.StudyInstanceUIDs)}, fake.err
}

func (fake *researchCohortServiceFake) ListResearchCohorts(_ context.Context, actor serviceTypes.ResearchCohortActor) ([]serviceTypes.ResearchCohort, error) {
	fake.actors = append(fake.actors, actor)
	return []serviceTypes.ResearchCohort{{ID: testControllerCohortID}}, fake.err
}

func (fake *researchCohortServiceFake) GetResearchCohort(_ context.Context, data serviceTypes.ResearchCohortRequest) (serviceTypes.ResearchCohort, error) {
	fake.requests = append(fake.requests, data)
	return serviceTypes.ResearchCohort{ID: data.CohortID}, fake.err
}

func (fake *researchCohortServiceFake) DeleteResearchCohort(_ context.Context, data serviceTypes.ResearchCohortRequest) error {
	fake.requests = append(fake.requests, data)
	return fake.err
}

func (fake *researchCohortServiceFake) FreezeResearchCohort(_ context.Context, data serviceTypes.ResearchCohortRequest) (serviceTypes.ResearchCohortSnapshot, error) {
	fake.requests = append(fake.requests, data)
	return serviceTypes.ResearchCohortSnapshot{Version: 1, StudyCount: 2}, fake.err
}

func (fake *researchCohortServiceFake) ExportResearchCohortJSONL(_ context.Context, data serviceTypes.ExportResearchCohort, start func(bool) io.Writer) (serviceTypes.PredictionsExportSummary, error) {
	fake.exports = append(fake.exports, data)
	if fake.err != nil {
		return serviceTypes.PredictionsExportSummary{}, fake.err
	}
	_, _ = io.WriteString(start(false), fake.body)
	return serviceTypes.PredictionsExportSummary{Rows: 1}, nil
}

func cohortRequest(method, target, body, role string, params map[string]string) *http.Request {
	request := predictionsRequest(target, predictionsIdentityFor(role), params)
	request.Method = method
	if body != "" {
		request.Body = io.NopCloser(strings.NewReader(body))
	}
	return request
}

func TestCreateResearchCohortReadsTheBodyAndTheSessionOnly(t *testing.T) {
	service := &researchCohortServiceFake{}
	controller := ResearchCohortController{ResearchCohortServiceInterface: service}
	recorder := httptest.NewRecorder()
	controller.CreateResearchCohort(recorder, cohortRequest(http.MethodPost, "/v1/inference/research/cohorts?tenantId=tenant-b",
		`{"name":"McGill pilot","description":"synthetic","studyInstanceUIDs":["1.2.826.0.1.3680043.10.9999.1"]}`, "ADMIN", nil))
	require.Equal(t, http.StatusCreated, recorder.Code)
	require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	body := decodePredictionsBody(t, recorder)
	require.Equal(t, testControllerCohortID, body["data"].(map[string]interface{})["id"])
	create := service.creates[0]
	require.Equal(t, "tenant-a", create.Actor.TenantID, "the session decides the tenant")
	require.Equal(t, "user-a", create.Actor.UserID)
	require.True(t, create.Actor.CanUseCohorts, "ADMIN holds research.cohorts")
	require.Equal(t, []string{"1.2.826.0.1.3680043.10.9999.1"}, create.StudyInstanceUIDs)

	for _, payload := range []string{`{"name":"x","tenantId":"tenant-b"}`, `not json`, `{"name":` + strings.Repeat(" ", maxResearchCohortBody) + `"x"}`} {
		recorder = httptest.NewRecorder()
		controller.CreateResearchCohort(recorder, cohortRequest(http.MethodPost, "/v1/inference/research/cohorts", payload, "ADMIN", nil))
		require.Equal(t, http.StatusBadRequest, recorder.Code)
	}
	require.Len(t, service.creates, 1)
}

func TestResearchCohortControllerPassesThePermissionAndThePath(t *testing.T) {
	t.Setenv("PACS_RESEARCH_MODEL_IDS", "EchoAlign")
	service := &researchCohortServiceFake{}
	controller := ResearchCohortController{ResearchCohortServiceInterface: service}
	params := map[string]string{"cohortId": testControllerCohortID}

	recorder := httptest.NewRecorder()
	controller.ListResearchCohorts(recorder, cohortRequest(http.MethodGet, "/v1/inference/research/cohorts", "", "USER", nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.False(t, service.actors[0].CanUseCohorts, "a baseline USER lacks research.cohorts")
	require.NotNil(t, service.actors[0].AllowModelName, "a USER's model access (research-only models) applies")
	require.False(t, service.actors[0].AllowModelName("EchoAlign"))

	request := cohortRequest(http.MethodGet, "/v1/inference/research/cohorts", "", "USER", nil)
	request = request.WithContext(accessctx.WithAccess(request.Context(), accessEntity.ForRole("USER",
		&accessEntity.CustomRole{ID: "r1", Name: "Researchers", Permissions: []string{accessEntity.PermResearchCohorts}, AllModels: true})))
	recorder = httptest.NewRecorder()
	controller.ListResearchCohorts(recorder, request)
	require.True(t, service.actors[1].CanUseCohorts, "a custom role can grant research.cohorts")

	for name, handler := range map[string]http.HandlerFunc{
		"get": controller.GetResearchCohort, "delete": controller.DeleteResearchCohort, "freeze": controller.FreezeResearchCohort,
	} {
		recorder = httptest.NewRecorder()
		handler(recorder, cohortRequest(http.MethodPost, "/x", "", "OWNER", params))
		require.Less(t, recorder.Code, 300, name)
	}
	for _, seen := range service.requests {
		require.Equal(t, testControllerCohortID, seen.CohortID)
		require.Equal(t, "tenant-a", seen.Actor.TenantID)
		require.Nil(t, seen.Actor.AllowModelName, "OWNER sees every model")
	}
}

func TestResearchCohortErrorsMapToStatuses(t *testing.T) {
	for code, status := range map[string]int{
		apiError.ForbiddenAccess:           http.StatusForbidden,
		apiError.MissingRecord:             http.StatusNotFound,
		apiError.InvalidPayload:            http.StatusBadRequest,
		apiError.DuplicateRecord:           http.StatusConflict,
		apiError.ExportPseudonymKeyMissing: http.StatusServiceUnavailable,
		apiError.ExportAuditUnavailable:    http.StatusServiceUnavailable,
		apiError.CohortAuditUnavailable:    http.StatusServiceUnavailable,
		"something else":                   http.StatusInternalServerError,
	} {
		service := &researchCohortServiceFake{err: errors.New(code)}
		controller := ResearchCohortController{ResearchCohortServiceInterface: service}
		recorder := httptest.NewRecorder()
		controller.ExportResearchCohortJSONL(recorder, cohortRequest(http.MethodGet, "/x/export.jsonl", "", "ADMIN",
			map[string]string{"cohortId": testControllerCohortID}))
		require.Equal(t, status, recorder.Code, code)
		require.NotEqual(t, "application/x-ndjson; charset=utf-8", recorder.Header().Get("Content-Type"), code)
	}

	recorder := httptest.NewRecorder()
	controller := ResearchCohortController{ResearchCohortServiceInterface: &researchCohortServiceFake{}}
	request := httptest.NewRequest(http.MethodGet, "/v1/inference/research/cohorts", nil)
	controller.ListResearchCohorts(recorder, request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, chi.NewRouteContext())))
	require.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func TestExportResearchCohortJSONLStreamsNDJSON(t *testing.T) {
	service := &researchCohortServiceFake{body: "{\"record\":\"summary\",\"cohort_id\":\"" + testControllerCohortID + "\"}\n"}
	controller := ResearchCohortController{
		ResearchCohortServiceInterface: service,
		Now:                            func() time.Time { return time.Date(2026, 12, 19, 9, 30, 5, 0, time.UTC) },
	}
	recorder := httptest.NewRecorder()
	controller.ExportResearchCohortJSONL(recorder, cohortRequest(http.MethodGet,
		"/v1/inference/research/cohorts/x/export.jsonl?version=2&results=false", "", "ADMIN",
		map[string]string{"cohortId": testControllerCohortID}))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "application/x-ndjson; charset=utf-8", recorder.Header().Get("Content-Type"))
	require.Equal(t, `attachment; filename="research-cohort-`+testControllerCohortID+`-20261219-093005.jsonl"`, recorder.Header().Get("Content-Disposition"))
	require.Equal(t, service.body, recorder.Body.String())
	export := service.exports[0]
	require.Equal(t, testControllerCohortID, export.CohortID)
	require.Equal(t, "2", export.Version)
	require.False(t, export.Options.IncludeResults)

	recorder = httptest.NewRecorder()
	controller.ExportResearchCohortJSONL(recorder, cohortRequest(http.MethodGet, "/x?results=maybe", "", "ADMIN",
		map[string]string{"cohortId": testControllerCohortID}))
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Len(t, service.exports, 1)
	require.Equal(t, "", safeCohortFileID("../.."))
	require.Equal(t, "f", safeCohortFileID(`"; rf`))
}

func TestResearchCohortsOpenAPIDocumentsTheRoutes(t *testing.T) {
	paths := openAPIMap(t, loadWorklistOpenAPI(t)["paths"])
	for path, methods := range map[string][]string{
		"/inference/research/cohorts":                         {"get", "post"},
		"/inference/research/cohorts/{cohortId}":              {"get", "delete"},
		"/inference/research/cohorts/{cohortId}/freeze":       {"post"},
		"/inference/research/cohorts/{cohortId}/export.jsonl": {"get"},
	} {
		for _, method := range methods {
			operation := openAPIMap(t, openAPIMap(t, paths[path])[method])
			responses := openAPIMap(t, operation["responses"])
			require.Contains(t, responses, "403", path+" "+method)
			require.Contains(t, operation["description"], "research.cohorts", path+" "+method)
		}
	}
}

func TestResearchCohortChangesThatCannotBeLoggedAnswer503(t *testing.T) {
	params := map[string]string{"cohortId": testControllerCohortID}
	service := &researchCohortServiceFake{err: errors.New(apiError.CohortAuditUnavailable)}
	controller := ResearchCohortController{ResearchCohortServiceInterface: service}
	for name, handler := range map[string]http.HandlerFunc{
		"create": controller.CreateResearchCohort, "freeze": controller.FreezeResearchCohort, "delete": controller.DeleteResearchCohort,
	} {
		recorder := httptest.NewRecorder()
		handler(recorder, cohortRequest(http.MethodPost, "/x", `{"name":"x","studyInstanceUIDs":["1.2.3.4"]}`, "ADMIN", params))
		require.Equal(t, http.StatusServiceUnavailable, recorder.Code, name)
		body := decodePredictionsBody(t, recorder)
		require.Equal(t, apiError.CohortAuditUnavailable, body["errorCode"], name)
	}
}
