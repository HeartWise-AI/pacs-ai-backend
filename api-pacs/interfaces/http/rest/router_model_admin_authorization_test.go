package rest

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
	iamEntity "api-pacs/module/iam/domain/entity"
	userServiceTypes "api-pacs/module/user/infrastructure/service/types"
)

func modelAdminRouter(role string, custom *accessEntity.CustomRole) http.Handler {
	respond := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: &worklistAuthCommandService{},
		IAMQueryServiceInterface:   &worklistAuthQueryService{role: role},
		UserQueryServiceInterface: &worklistPolicyQueryService{
			status: userServiceTypes.PolicyStatus{EnforcementActive: true},
		},
		AccessResolver: &stubAccessResolver{custom: custom},
	}
	router := chi.NewRouter()
	router.Route("/v1/inference", func(r chi.Router) {
		r.Use(middleware.ModelAdminAuthGuard)
		r.Use(middleware.PolicyAcceptanceGuard)
		r.Use(middleware.BindSessionPrincipal)

		r.With(middleware.RequirePermission(accessEntity.PermModelsRead)).Get("/gpus", respond)
		r.With(middleware.RequirePermission(accessEntity.PermModelsRegister)).Post("/model/add", respond)
		r.With(middleware.RequirePermission(accessEntity.PermModelsRead)).Get("/model/list", respond)
		r.With(middleware.RequireAnyPermission(accessEntity.PermModelsDeploy, accessEntity.PermModelsRollback)).Post("/model/{ID}/versions/{versionID}/deploy", respond)
		r.With(middleware.RequirePermission(accessEntity.PermModelsMove)).Post("/model/{ID}/gpu-placement", respond)
		r.With(middleware.RequirePermission(accessEntity.PermModelsDecommission)).Delete("/model/{ID}/remove", respond)
		r.With(middleware.RequirePermission(accessEntity.PermModelsLifecycle)).Post("/model/container/{containerID}/stop", respond)
		r.With(middleware.RequirePermission(accessEntity.PermModelsPublish)).Post("/model/versions/publish", respond)
		r.With(middleware.RequirePermission(accessEntity.PermModelsApprove)).Post("/deployment-plans/{id}/approvals", respond)
	})
	return router
}

func TestModelAdminPermissionMatrix(t *testing.T) {
	type route = [2]string
	readRoutes := []route{{http.MethodGet, "/v1/inference/gpus"}, {http.MethodGet, "/v1/inference/model/list"}}
	deployRoutes := []route{{http.MethodPost, "/v1/inference/model/m1/versions/v1/deploy"}}
	moveRoutes := []route{{http.MethodPost, "/v1/inference/model/m1/gpu-placement"}}
	lifecycleRoutes := []route{{http.MethodPost, "/v1/inference/model/container/c1/stop"}}
	decommissionRoutes := []route{{http.MethodDelete, "/v1/inference/model/m1/remove"}}
	registerRoutes := []route{{http.MethodPost, "/v1/inference/model/add"}}
	publishRoutes := []route{{http.MethodPost, "/v1/inference/model/versions/publish"}}
	approveRoutes := []route{{http.MethodPost, "/v1/inference/deployment-plans/p1/approvals"}}

	t.Run("unauthenticated", func(t *testing.T) {
		router := modelAdminRouter(iamEntity.UserRole, nil)
		req := httptest.NewRequest(http.MethodGet, "/v1/inference/model/list", nil)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		require.Equal(t, http.StatusUnauthorized, recorder.Code)
	})

	t.Run("owner and admin hold every action", func(t *testing.T) {
		for _, role := range []string{iamEntity.OwnerRole, iamEntity.AdminRole} {
			router := modelAdminRouter(role, nil)
			requireRoutes(t, router, readRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, deployRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, moveRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, lifecycleRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, decommissionRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, registerRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, publishRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, approveRoutes, http.StatusNoContent, role)
		}
	})

	t.Run("read-only custom role", func(t *testing.T) {
		router := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsRead},
		})
		requireRoutes(t, router, readRoutes, http.StatusNoContent, "read")
		requireRoutes(t, router, deployRoutes, http.StatusForbidden, "read")
		requireRoutes(t, router, moveRoutes, http.StatusForbidden, "read")
		requireRoutes(t, router, lifecycleRoutes, http.StatusForbidden, "read")
		requireRoutes(t, router, decommissionRoutes, http.StatusForbidden, "read")
		requireRoutes(t, router, publishRoutes, http.StatusForbidden, "read")
	})

	t.Run("deploy alone cannot publish delete move or stop", func(t *testing.T) {
		router := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsDeploy},
		})
		requireRoutes(t, router, deployRoutes, http.StatusNoContent, "deploy")
		requireRoutes(t, router, publishRoutes, http.StatusForbidden, "deploy")
		requireRoutes(t, router, decommissionRoutes, http.StatusForbidden, "deploy")
		requireRoutes(t, router, moveRoutes, http.StatusForbidden, "deploy")
		requireRoutes(t, router, lifecycleRoutes, http.StatusForbidden, "deploy")
		requireRoutes(t, router, approveRoutes, http.StatusForbidden, "deploy")
	})

	t.Run("legacy models.manage keeps pre-A3 actions without publish approve", func(t *testing.T) {
		router := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsManage},
		})
		requireRoutes(t, router, readRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, deployRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, moveRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, lifecycleRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, decommissionRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, registerRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, publishRoutes, http.StatusForbidden, "manage")
		requireRoutes(t, router, approveRoutes, http.StatusForbidden, "manage")
	})

	t.Run("approver and decommissioner and publisher", func(t *testing.T) {
		approver := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsApprove},
		})
		requireRoutes(t, approver, approveRoutes, http.StatusNoContent, "approver")
		requireRoutes(t, approver, deployRoutes, http.StatusForbidden, "approver")

		decommissioner := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsDecommission},
		})
		requireRoutes(t, decommissioner, decommissionRoutes, http.StatusNoContent, "decommissioner")
		requireRoutes(t, decommissioner, deployRoutes, http.StatusForbidden, "decommissioner")

		publisher := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsPublish},
		})
		requireRoutes(t, publisher, publishRoutes, http.StatusNoContent, "publisher")
		requireRoutes(t, publisher, deployRoutes, http.StatusForbidden, "publisher")
	})
}

func TestModelAdminMachineTokenSiteAndAudience(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	t.Setenv("PACS_SITE_MACHINE_TOKEN_KEY", "test-site-machine-key-32bytes!!")
	key := identity.TokenKey()
	now := time.Now().UTC()
	token, err := identity.MintToken(identity.Claims{
		Subject: "agent-1", Kind: identity.KindMachine, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", Scopes: []string{accessEntity.PermModelsDeploy},
		ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
	}, key, now)
	require.NoError(t, err)

	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: &worklistAuthCommandService{},
		IAMQueryServiceInterface:   &worklistAuthQueryService{role: iamEntity.UserRole},
		UserQueryServiceInterface: &worklistPolicyQueryService{
			status: userServiceTypes.PolicyStatus{EnforcementActive: true},
		},
		AccessResolver: &stubAccessResolver{},
	}
	router := chi.NewRouter()
	router.Route("/v1/inference", func(r chi.Router) {
		r.Use(middleware.ModelAdminAuthGuard)
		r.Use(middleware.BindSessionPrincipal)
		r.With(middleware.RequirePermission(accessEntity.PermModelsDeploy)).Post("/model/{ID}/versions/{versionID}/deploy", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		r.With(middleware.RequirePermission(accessEntity.PermModelsLifecycle)).Post("/model/container/{containerID}/stop", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	})

	deploy := httptest.NewRequest(http.MethodPost, "/v1/inference/model/m1/versions/v1/deploy", nil)
	deploy.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, deploy)
	require.Equal(t, http.StatusNoContent, recorder.Code)

	stop := httptest.NewRequest(http.MethodPost, "/v1/inference/model/container/c1/stop", nil)
	stop.Header.Set("Authorization", "Bearer "+token)
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, stop)
	require.Equal(t, http.StatusForbidden, recorder.Code)

	t.Setenv("PACS_SITE_ID", "site-b")
	crossSite := httptest.NewRequest(http.MethodPost, "/v1/inference/model/m1/versions/v1/deploy", nil)
	crossSite.Header.Set("Authorization", "Bearer "+token)
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, crossSite)
	require.Equal(t, http.StatusUnauthorized, recorder.Code)
}
