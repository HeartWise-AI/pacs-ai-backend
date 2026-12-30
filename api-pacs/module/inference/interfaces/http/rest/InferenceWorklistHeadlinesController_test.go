package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/inference/application"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type headlinesQueryService struct {
	application.InferenceQueryServiceInterface
	asked []serviceTypes.GetWorklistHeadlines
	err   error
}

func (service *headlinesQueryService) GetWorklistHeadlines(_ context.Context, data serviceTypes.GetWorklistHeadlines) (serviceTypes.WorklistHeadlines, error) {
	service.asked = append(service.asked, data)
	return serviceTypes.WorklistHeadlines{Studies: map[string]serviceTypes.WorklistHeadline{
		"1.2.826.0.1.3680043.8.498.1": {Level: "none", Lines: []serviceTypes.WorklistHeadlineLine{}},
	}, NotRead: []string{}}, service.err
}

func postHeadlines(service *headlinesQueryService, tenantID, body string, access *accessEntity.Access) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/inference/worklist/headlines", strings.NewReader(body))
	if tenantID != "" {
		ctx := context.WithValue(request.Context(), iamTypes.TenantIDCtx, tenantID)
		request = request.WithContext(context.WithValue(ctx, iamTypes.RoleCtx, iamEntity.UserRole))
	}
	if access != nil {
		request = request.WithContext(accessctx.WithAccess(request.Context(), *access))
	}
	recorder := httptest.NewRecorder()
	(&InferenceQueryController{InferenceQueryServiceInterface: service}).GetWorklistHeadlines(recorder, request)
	return recorder
}

func TestGetWorklistHeadlines(t *testing.T) {
	const body = `{"studyInstanceUIDs":["1.2.826.0.1.3680043.8.498.1","1.2.826.0.1.3680043.8.498.2"]}`
	everything := accessEntity.ForRole(iamEntity.UserRole, nil)
	service := &headlinesQueryService{}
	recorder := postHeadlines(service, "tenant-a", body, &everything)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	require.JSONEq(t, `{"studies":{"1.2.826.0.1.3680043.8.498.1":{"headline":null,"level":"none","provisional":false,"modelName":"","lines":[]}},"notRead":[]}`,
		string(decodeWorklistResponse(t, recorder).Data))
	require.Len(t, service.asked, 1)
	require.Equal(t, "tenant-a", service.asked[0].TenantID)
	require.Equal(t, []string{"1.2.826.0.1.3680043.8.498.1", "1.2.826.0.1.3680043.8.498.2"}, service.asked[0].StudyInstanceUIDs)

	require.Equal(t, http.StatusUnauthorized, postHeadlines(service, "", body, &everything).Code)
	for _, bad := range []string{``, `[]`, `{"studyInstanceUIDs":"1.2"}`, body + `{}`, `{"studyInstanceUIDs":[],"tenantId":"tenant-b"}`,
		`{"studyInstanceUIDs":["` + strings.Repeat("1", maximumWorklistHeadlinesBody) + `"]}`} {
		require.Equal(t, http.StatusBadRequest, postHeadlines(service, "tenant-a", bad, &everything).Code)
	}
	require.Len(t, service.asked, 1)

	for code, status := range map[string]int{apiError.InvalidPayload: http.StatusBadRequest, apiError.InferenceResultServiceUnavailable: http.StatusServiceUnavailable} {
		require.Equal(t, status, postHeadlines(&headlinesQueryService{err: errors.New(code)}, "tenant-a", body, &everything).Code)
	}
}

// The models a user may see are those of the latest results.
func TestWorklistHeadlinesUseTheModelAccessOfTheLatestResults(t *testing.T) {
	restricted := restrictedAccess("PanEcho")
	service := &headlinesQueryService{}
	require.Equal(t, http.StatusOK, postHeadlines(service, "tenant-a", `{"studyInstanceUIDs":["1.2"]}`, &restricted).Code)
	panecho, other := "PanEcho", "deepcoro-jepa"
	results := serviceTypes.StudyLatestModelResults{Results: []serviceTypes.StudyLatestModelResult{
		{ModelName: "PanEcho", ArtifactModelID: &panecho}, {ModelName: "DeepCORO-JEPA", ArtifactModelID: &other}, {ModelName: "Unknown"},
	}}
	kept := service.asked[0].Allowed(results)
	require.Equal(t, filterLatestResults(restricted, results).Results, kept.Results)
	require.Len(t, kept.Results, 1)
}

func TestWorklistOpenAPIDocumentsTheHeadlines(t *testing.T) {
	document := loadWorklistOpenAPI(t)
	operation := openAPIMap(t, openAPIMap(t, openAPIMap(t, document["paths"])["/inference/worklist/headlines"])["post"])
	require.Contains(t, operation["description"], "authenticated tenant user")
	require.Contains(t, operation["description"], "WORKLIST_HEADLINES_ENABLED")
	for _, status := range []string{"200", "400", "401", "403", "404", "503"} {
		require.Contains(t, operation["responses"], status)
	}
	schemas := openAPIMap(t, openAPIMap(t, document["components"])["schemas"])
	data := openAPIMap(t, openAPIMap(t, openAPIMap(t, schemas["WorklistHeadlinesResponse"])["properties"])["data"])
	require.ElementsMatch(t, []interface{}{"studies", "notRead"}, data["required"])
	require.Contains(t, data["properties"], "notRead")
	headline := openAPIMap(t, schemas["WorklistHeadline"])
	require.ElementsMatch(t, []interface{}{"headline", "level", "provisional", "modelName", "lines"}, headline["required"])
}
