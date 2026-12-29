package rest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	iamService "api-pacs/module/iam/infrastructure/service"
	iamREST "api-pacs/module/iam/interfaces/http/rest"
	userServiceTypes "api-pacs/module/user/infrastructure/service/types"
)

type archiveLinkedUsers struct {
	role string
	err  error
}

func (users archiveLinkedUsers) ResolveLinkedUser(_ context.Context, tenantID, externalUID string) (userServiceTypes.GetTenantUser, error) {
	if users.err != nil {
		return userServiceTypes.GetTenantUser{}, users.err
	}
	if tenantID != "tenant-a" || externalUID != "ext-1" {
		return userServiceTypes.GetTenantUser{}, iamService.ErrHandoffNotLinked
	}
	return userServiceTypes.GetTenantUser{ID: "user-a", Role: users.role}, nil
}

func archiveRouter(users archiveLinkedUsers, policy userServiceTypes.PolicyStatus) http.Handler {
	middleware := &iamMiddleware.IAMMiddleware{UserQueryServiceInterface: &worklistPolicyQueryService{status: policy}}
	handoff := &iamREST.HandoffController{LinkedUsers: users, ServiceToken: "secret"}
	respond := func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(iamTypes.TenantIDCtx) != "tenant-a" || r.Context().Value(iamTypes.UserIDCtx) != "user-a" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	router := chi.NewRouter()
	mountArchiveStudyRoutes(router, archiveStudyGuards{
		linkedUser: handoff.LinkedUserGuard(middleware.WithUser), policy: middleware.PolicyAcceptanceGuard,
		processing: middleware.RequirePermission(accessEntity.PermProcessingManage), allModels: middleware.RequireAllModels,
	}, archiveStudyHandlers{list: respond, run: respond})
	return router
}

func archiveStatus(router http.Handler, path string, change func(*http.Request)) int {
	request := httptest.NewRequest(http.MethodPost, path, nil)
	request.Header.Set("Authorization", "Bearer secret")
	request.Header.Set("X-Tenant-ID", "tenant-a")
	request.Header.Set("X-External-User-ID", "ext-1")
	if change != nil {
		change(request)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder.Code
}

func TestArchiveRoutesKeepTheUsersOwnPermissions(t *testing.T) {
	member := archiveRouter(archiveLinkedUsers{role: iamEntity.UserRole}, userServiceTypes.PolicyStatus{})
	require.Equal(t, http.StatusNoContent, archiveStatus(member, "/archive/studies", nil))
	require.Equal(t, http.StatusForbidden, archiveStatus(member, "/archive/studies/run", nil), "a run needs processing.manage")

	admin := archiveRouter(archiveLinkedUsers{role: iamEntity.AdminRole}, userServiceTypes.PolicyStatus{})
	require.Equal(t, http.StatusNoContent, archiveStatus(admin, "/archive/studies/run", nil))

	unaccepted := archiveRouter(archiveLinkedUsers{role: iamEntity.AdminRole}, userServiceTypes.PolicyStatus{EnforcementActive: true, AcceptanceRequired: true})
	require.Equal(t, http.StatusPreconditionRequired, archiveStatus(unaccepted, "/archive/studies", nil))
}

func TestArchiveRoutesNeedTheServiceTokenTheInternalNetworkAndALinkedUser(t *testing.T) {
	router := archiveRouter(archiveLinkedUsers{role: iamEntity.AdminRole}, userServiceTypes.PolicyStatus{})
	for _, path := range []string{"/archive/studies", "/archive/studies/run"} {
		require.Equal(t, http.StatusUnauthorized, archiveStatus(router, path, func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong") }))
		require.Equal(t, http.StatusUnauthorized, archiveStatus(router, path, func(r *http.Request) { r.Header.Del("Authorization") }))
		require.Equal(t, http.StatusNotFound, archiveStatus(router, path, func(r *http.Request) { r.Header.Set("X-Real-IP", "203.0.113.5") }))
		require.Equal(t, http.StatusForbidden, archiveStatus(router, path, func(r *http.Request) { r.Header.Set("X-Tenant-ID", "tenant-b") }))
		require.Equal(t, http.StatusForbidden, archiveStatus(router, path, func(r *http.Request) { r.Header.Del("X-External-User-ID") }))
	}
	suspended := archiveRouter(archiveLinkedUsers{err: iamService.ErrHandoffNotAllowed}, userServiceTypes.PolicyStatus{})
	require.Equal(t, http.StatusForbidden, archiveStatus(suspended, "/archive/studies", nil))
}
