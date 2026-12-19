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
	userServiceTypes "api-pacs/module/user/infrastructure/service/types"
)

func TestResearchCohortRoutesRequireTheResearchCohortsPermission(t *testing.T) {
	routes := []struct{ method, path string }{
		{http.MethodGet, "/research/cohorts"},
		{http.MethodPost, "/research/cohorts"},
		{http.MethodGet, "/research/cohorts/00000000-0000-4000-8000-000000000001"},
		{http.MethodDelete, "/research/cohorts/00000000-0000-4000-8000-000000000001"},
		{http.MethodPost, "/research/cohorts/00000000-0000-4000-8000-000000000001/freeze"},
		{http.MethodGet, "/research/cohorts/00000000-0000-4000-8000-000000000001/export.jsonl"},
	}
	for role, expected := range map[string]int{
		iamEntity.UserRole:  http.StatusForbidden,
		iamEntity.AdminRole: http.StatusNoContent,
		iamEntity.OwnerRole: http.StatusNoContent,
	} {
		router := chi.NewRouter()
		calls := 0
		respond := func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusNoContent) }
		policy := &worklistPolicyQueryService{status: userServiceTypes.PolicyStatus{EnforcementActive: true}}
		middleware := &iamMiddleware.IAMMiddleware{
			IAMCommandServiceInterface: &worklistAuthCommandService{},
			IAMQueryServiceInterface:   &worklistAuthQueryService{role: role},
			UserQueryServiceInterface:  policy,
		}
		mountResearchCohortRoutes(router, middleware.TokenSessionAuthGuard, middleware.PolicyAcceptanceGuard,
			middleware.RequirePermission(accessEntity.PermResearchCohorts),
			researchCohortHandlers{list: respond, create: respond, get: respond, remove: respond, freeze: respond, export: respond})

		for _, route := range routes {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, authenticatedWorklistRequest(route.method, route.path))
			require.Equal(t, expected, recorder.Code, role+" "+route.method+" "+route.path)

			recorder = httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(route.method, route.path, nil))
			require.Equal(t, http.StatusUnauthorized, recorder.Code, route.path)

			policy.status.AcceptanceRequired = true
			recorder = httptest.NewRecorder()
			router.ServeHTTP(recorder, authenticatedWorklistRequest(route.method, route.path))
			require.Equal(t, http.StatusPreconditionRequired, recorder.Code, route.path)
			policy.status.AcceptanceRequired = false
		}
		if expected == http.StatusForbidden {
			require.Zero(t, calls, "a refused request never reaches a handler")
		} else {
			require.Equal(t, len(routes), calls)
		}
	}
}
