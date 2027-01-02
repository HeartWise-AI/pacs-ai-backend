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

// Off by default (404); on, it stands behind the session and the policy of /worklist/status.
func TestWorklistHeadlinesRouteFollowsItsSetting(t *testing.T) {
	policy := &worklistPolicyQueryService{status: userServiceTypes.PolicyStatus{EnforcementActive: true}}
	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: &worklistAuthCommandService{},
		IAMQueryServiceInterface:   &worklistAuthQueryService{role: iamEntity.UserRole},
		UserQueryServiceInterface:  policy,
	}
	respond := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	ask := func(setting string, signedIn bool) int {
		t.Setenv("WORKLIST_HEADLINES_ENABLED", setting)
		router := chi.NewRouter()
		mountInferenceWorklistRoutes(router, middleware.TokenSessionAuthGuard, middleware.PolicyAcceptanceGuard,
			middleware.RequirePermission(accessEntity.PermModelsUse), middleware.RequirePermission(accessEntity.PermProcessingManage), middleware.RequireAllModels,
			inferenceWorklistHandlers{
				getStatuses: respond, getHeadlines: respond, streamEvents: respond, getRunHistory: respond, getRunDetail: respond,
				getExecutionResult: respond, reprocessStudy: respond, reprocessStudies: respond, getLatestResults: respond,
				getExecutionReport: respond, getStudyJobReport: respond, runStudyModel: respond, getStudyMedia: respond,
				getStudyMediaFile: respond, cancelRun: respond, getRunLabels: respond, addRunLabel: respond, removeRunLabel: respond,
				getRunLabelCatalog: respond,
			})
		request := httptest.NewRequest(http.MethodPost, "/worklist/headlines", nil)
		if signedIn {
			request = authenticatedWorklistRequest(http.MethodPost, "/worklist/headlines")
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder.Code
	}

	for _, off := range []string{"", "false", "0", "yes please"} {
		require.Equal(t, http.StatusNotFound, ask(off, true), off)
	}
	require.Equal(t, http.StatusNoContent, ask("true", true))
	require.Equal(t, http.StatusUnauthorized, ask("true", false))
	policy.status.AcceptanceRequired = true
	require.Equal(t, http.StatusPreconditionRequired, ask("true", true))
}
