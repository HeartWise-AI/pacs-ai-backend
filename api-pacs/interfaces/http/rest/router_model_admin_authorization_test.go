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

func noContent(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

func modelAdminPermissionTestHandlers() modelAdminPermissionHandlers {
	return modelAdminPermissionHandlers{
		getGPUs: noContent, getGPUPlacementPlan: noContent, addModel: noContent, listModels: noContent,
		listVersions: noContent, listDeploymentAudit: noContent,
		getPredictionActivation: noContent, getDeploymentActivation: noContent,
		deployVersion: noContent, moveGPU: noContent,
		getDeployment: noContent, streamDeploymentEvents: noContent,
		previewDecommission: noContent, decommissionModel: noContent,
		removeModel: noContent, updateModel: noContent,
		restartContainer: noContent, startContainer: noContent, stopContainer: noContent, containerInfo: noContent,
	}
}

func modelAdminRouter(role string, custom *accessEntity.CustomRole) http.Handler {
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
		mountModelAdminPermissionRoutes(
			r,
			middleware.BindSessionPrincipal,
			middleware.RequirePermission,
			middleware.RequireAnyPermission,
			modelAdminPermissionTestHandlers(),
		)
	})
	return router
}

func TestModelAdminPermissionMatrix(t *testing.T) {
	type route = [2]string
	readRoutes := []route{
		{http.MethodGet, "/v1/inference/gpus"},
		{http.MethodGet, "/v1/inference/gpus/placement-plan"},
		{http.MethodGet, "/v1/inference/model/list"},
		{http.MethodGet, "/v1/inference/model/deployment-audit"},
		{http.MethodGet, "/v1/inference/model/prediction-activation"},
		{http.MethodGet, "/v1/inference/model/m1/versions"},
		{http.MethodGet, "/v1/inference/model/m1/activations/a1"},
		{http.MethodGet, "/v1/inference/model/m1/deployments/d1"},
		{http.MethodGet, "/v1/inference/model/m1/deployments/d1/events"},
		{http.MethodGet, "/v1/inference/model/container/c1/info"},
	}
	deployRoutes := []route{{http.MethodPost, "/v1/inference/model/m1/versions/v1/deploy"}}
	moveRoutes := []route{{http.MethodPost, "/v1/inference/model/m1/gpu-placement"}}
	lifecycleRoutes := []route{
		{http.MethodPost, "/v1/inference/model/container/c1/stop"},
		{http.MethodPost, "/v1/inference/model/container/c1/start"},
		{http.MethodPost, "/v1/inference/model/container/c1/restart"},
	}
	decommissionRoutes := []route{
		{http.MethodDelete, "/v1/inference/model/m1/remove"},
		{http.MethodPost, "/v1/inference/model/m1/decommission"},
	}
	previewRoutes := []route{{http.MethodGet, "/v1/inference/model/m1/decommission/preview"}}
	registerRoutes := []route{
		{http.MethodPost, "/v1/inference/model/add"},
		{http.MethodPut, "/v1/inference/model/m1/update"},
	}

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
			requireRoutes(t, router, previewRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, deployRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, moveRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, lifecycleRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, decommissionRoutes, http.StatusNoContent, role)
			requireRoutes(t, router, registerRoutes, http.StatusNoContent, role)
		}
	})

	t.Run("read-only custom role", func(t *testing.T) {
		router := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsRead},
		})
		requireRoutes(t, router, readRoutes, http.StatusNoContent, "read")
		requireRoutes(t, router, previewRoutes, http.StatusNoContent, "read")
		requireRoutes(t, router, deployRoutes, http.StatusForbidden, "read")
		requireRoutes(t, router, moveRoutes, http.StatusForbidden, "read")
		requireRoutes(t, router, lifecycleRoutes, http.StatusForbidden, "read")
		requireRoutes(t, router, decommissionRoutes, http.StatusForbidden, "read")
		requireRoutes(t, router, registerRoutes, http.StatusForbidden, "read")
	})

	t.Run("deploy alone cannot delete move or stop", func(t *testing.T) {
		router := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsDeploy},
		})
		requireRoutes(t, router, deployRoutes, http.StatusNoContent, "deploy")
		requireRoutes(t, router, previewRoutes, http.StatusForbidden, "deploy")
		requireRoutes(t, router, decommissionRoutes, http.StatusForbidden, "deploy")
		requireRoutes(t, router, moveRoutes, http.StatusForbidden, "deploy")
		requireRoutes(t, router, lifecycleRoutes, http.StatusForbidden, "deploy")
	})

	t.Run("deployment audit requires models.read", func(t *testing.T) {
		router := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsDeploy},
		})
		requireRoutes(t, router, []route{{http.MethodGet, "/v1/inference/model/deployment-audit"}}, http.StatusForbidden, "deploy-no-read")
		reader := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsRead},
		})
		requireRoutes(t, reader, []route{{http.MethodGet, "/v1/inference/model/deployment-audit"}}, http.StatusNoContent, "read-audit")
	})

	t.Run("legacy models.manage keeps pre-A3 actions", func(t *testing.T) {
		router := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsManage},
		})
		requireRoutes(t, router, readRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, previewRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, deployRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, moveRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, lifecycleRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, decommissionRoutes, http.StatusNoContent, "manage")
		requireRoutes(t, router, registerRoutes, http.StatusNoContent, "manage")
	})

	t.Run("decommissioner and rollback-only", func(t *testing.T) {
		decommissioner := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsDecommission},
		})
		requireRoutes(t, decommissioner, decommissionRoutes, http.StatusNoContent, "decommissioner")
		requireRoutes(t, decommissioner, previewRoutes, http.StatusNoContent, "decommissioner")
		requireRoutes(t, decommissioner, deployRoutes, http.StatusForbidden, "decommissioner")

		rollback := modelAdminRouter(iamEntity.UserRole, &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsRollback},
		})
		requireRoutes(t, rollback, deployRoutes, http.StatusNoContent, "rollback")
		requireRoutes(t, rollback, moveRoutes, http.StatusForbidden, "rollback")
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
		mountModelAdminPermissionRoutes(
			r,
			middleware.BindSessionPrincipal,
			middleware.RequirePermission,
			middleware.RequireAnyPermission,
			modelAdminPermissionTestHandlers(),
		)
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

func TestModelAdminDelegatedTokenAndExpiredSession(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	t.Setenv("PACS_SITE_MACHINE_TOKEN_KEY", "test-site-machine-key-32bytes!!")
	key := identity.TokenKey()
	now := time.Now().UTC()

	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: &worklistAuthCommandService{},
		IAMQueryServiceInterface:   &worklistAuthQueryService{role: iamEntity.UserRole},
		UserQueryServiceInterface: &worklistPolicyQueryService{
			status: userServiceTypes.PolicyStatus{EnforcementActive: true},
		},
		AccessResolver: &stubAccessResolver{custom: &accessEntity.CustomRole{
			Permissions: []string{accessEntity.PermModelsDeploy},
		}},
	}
	router := chi.NewRouter()
	router.Route("/v1/inference", func(r chi.Router) {
		r.Use(middleware.ModelAdminAuthGuard)
		mountModelAdminPermissionRoutes(
			r,
			middleware.BindSessionPrincipal,
			middleware.RequirePermission,
			middleware.RequireAnyPermission,
			modelAdminPermissionTestHandlers(),
		)
	})

	delegated, err := identity.MintToken(identity.Claims{
		Subject: "agent-1", Kind: identity.KindDelegated, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", OnBehalfOf: "human-1", Scopes: []string{accessEntity.PermModelsDeploy},
		ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
	}, key, now)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v1/inference/model/m1/versions/v1/deploy", nil)
	req.Header.Set("Authorization", "Bearer "+delegated)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusNoContent, recorder.Code)

	expired, err := identity.MintToken(identity.Claims{
		Subject: "agent-1", Kind: identity.KindMachine, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", Scopes: []string{accessEntity.PermModelsDeploy},
		IssuedAtUnix:  now.Add(-10 * time.Minute).Unix(),
		ExpiresAtUnix: now.Add(-time.Minute).Unix(),
	}, key, now.Add(-10*time.Minute))
	require.NoError(t, err)
	expiredReq := httptest.NewRequest(http.MethodPost, "/v1/inference/model/m1/versions/v1/deploy", nil)
	expiredReq.Header.Set("Authorization", "Bearer "+expired)
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, expiredReq)
	require.Equal(t, http.StatusUnauthorized, recorder.Code)

	// Revoked/unknown session tokens are refused by ModelAdminAuthGuard.
	revoked := httptest.NewRequest(http.MethodGet, "/v1/inference/model/list", nil)
	revoked.Header.Set("Authorization", "Bearer revoked-session")
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, revoked)
	require.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func TestModelAdminRoutesShareSingleModelMountWithFeedbackAndProxy(t *testing.T) {
	// Production InitRouter must register admin, feedback, and proxy under one
	// /model tree. A second Route("/model") panics in chi.
	require.Panics(t, func() {
		r := chi.NewRouter()
		mountModelAdminPermissionRoutes(r, passthrough, requirePerm, requireAnyPerm, modelAdminPermissionTestHandlers())
		r.Route("/model", func(_ chi.Router) {})
	})
	require.NotPanics(t, func() {
		r := chi.NewRouter()
		mountModelAdminGPURoutes(r, passthrough, requirePerm, modelAdminPermissionTestHandlers())
		r.Route("/model", func(r chi.Router) {
			mountModelAdminModelRoutes(r, passthrough, requirePerm, requireAnyPerm, modelAdminPermissionTestHandlers())
			mountInferenceFeedbackAdminRoutes(r, passthrough, inferenceFeedbackAdminHandlers{list: noContent, reportCounts: noContent})
			r.Route("/proxy", func(r chi.Router) {
				r.Get("/available", noContent)
			})
		})
	})
}

func passthrough(next http.Handler) http.Handler { return next }

func requirePerm(string) func(http.Handler) http.Handler {
	return passthrough
}

func requireAnyPerm(...string) func(http.Handler) http.Handler {
	return passthrough
}
