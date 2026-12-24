package rest

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	reportTemplateREST "api-pacs/module/reporttemplate/interfaces/http/rest"
	userServiceTypes "api-pacs/module/user/infrastructure/service/types"
)

var reportTemplateRoutes = []struct{ method, path string }{
	{http.MethodGet, "/report-templates"},
	{http.MethodPost, "/report-templates"},
	{http.MethodGet, "/report-templates/builtin-coro"},
	{http.MethodPut, "/report-templates/builtin-coro"},
	{http.MethodDelete, "/report-templates/builtin-coro"},
	{http.MethodPut, "/report-templates/builtin-coro/sharing"},
	{http.MethodPost, "/report-templates/builtin-coro/duplicate"},
	{http.MethodGet, "/report-templates/builtin-coro/versions"},
	{http.MethodPost, "/report-templates/builtin-coro/render"},
	{http.MethodGet, "/report-elements"},
	{http.MethodPost, "/report-elements/studies/1.2.3/resolve"},
}

func reportTemplateRouter(role string) (*chi.Mux, *worklistPolicyQueryService, *int) {
	calls := 0
	respond := func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusNoContent) }
	policy := &worklistPolicyQueryService{status: userServiceTypes.PolicyStatus{EnforcementActive: true}}
	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: &worklistAuthCommandService{},
		IAMQueryServiceInterface:   &worklistAuthQueryService{role: role},
		UserQueryServiceInterface:  policy,
	}
	router := chi.NewRouter()
	mountReportTemplateRoutes(router, middleware.TokenSessionAuthGuard, middleware.PolicyAcceptanceGuard,
		middleware.RequirePermission(accessEntity.PermReportTemplatesUse), reportTemplateREST.Handlers{
			List: respond, Get: respond, Create: respond, Duplicate: respond, Update: respond, Share: respond, Delete: respond,
			Versions: respond, Render: respond, Library: respond, Resolve: respond})
	return router, policy, &calls
}

func status(router http.Handler, request *http.Request) int {
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder.Code
}

func TestReportTemplateRoutesDoNotExistWhileTheFeatureIsOff(t *testing.T) {
	for _, value := range []string{"", "false", "0", "on?"} {
		t.Setenv("REPORT_TEMPLATES_ENABLED", value)
		router, _, calls := reportTemplateRouter(iamEntity.OwnerRole)
		for _, route := range reportTemplateRoutes {
			require.Equal(t, http.StatusNotFound, status(router, authenticatedWorklistRequest(route.method, route.path)), route.path)
		}
		require.Zero(t, *calls)
	}
}

func TestReportTemplateRoutesNeedASessionThePoliciesAndThePermission(t *testing.T) {
	t.Setenv("REPORT_TEMPLATES_ENABLED", "true")
	for role, expected := range map[string]int{
		iamEntity.UserRole: http.StatusNoContent, iamEntity.AdminRole: http.StatusNoContent, iamEntity.OwnerRole: http.StatusNoContent,
		"UNKNOWN": http.StatusForbidden,
	} {
		router, policy, calls := reportTemplateRouter(role)
		for _, route := range reportTemplateRoutes {
			require.Equal(t, expected, status(router, authenticatedWorklistRequest(route.method, route.path)), role+route.path)
			require.Equal(t, http.StatusUnauthorized, status(router, httptest.NewRequest(route.method, route.path, nil)), route.path)
			policy.status.AcceptanceRequired = true
			require.Equal(t, http.StatusPreconditionRequired, status(router, authenticatedWorklistRequest(route.method, route.path)), route.path)
			policy.status.AcceptanceRequired = false
		}
		if expected == http.StatusForbidden {
			require.Zero(t, *calls)
		} else {
			require.Equal(t, len(reportTemplateRoutes), *calls)
		}
	}
}
