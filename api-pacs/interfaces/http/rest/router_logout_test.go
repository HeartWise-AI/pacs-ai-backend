package rest

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/segmentio/ksuid"
	"github.com/stretchr/testify/require"

	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	iamEntity "api-pacs/module/iam/domain/entity"
	iamRepository "api-pacs/module/iam/infrastructure/repository"
	iamService "api-pacs/module/iam/infrastructure/service"
	iamServiceTypes "api-pacs/module/iam/infrastructure/service/types"
	iamRest "api-pacs/module/iam/interfaces/http/rest"
)

// TestLogoutEndsOnlyTheCallersSession signs one of two devices out and then
// replays its token, as someone holding a copy of it would.
func TestLogoutEndsOnlyTheCallersSession(t *testing.T) {
	redis := newLoginAuditRedis()
	command := &iamService.IAMCommandService{IAMCommandRepositoryInterface: &iamRepository.IAMCommandRepository{RedisDBHandlerInterface: redis}}
	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: command,
		IAMQueryServiceInterface: &iamService.IAMQueryService{
			IAMQueryRepositoryInterface: &iamRepository.IAMQueryRepository{RedisDBHandlerInterface: redis},
		},
	}
	controller := iamRest.IAMCommandController{IAMCommandServiceInterface: command, IAMQueryServiceInterface: middleware.IAMQueryServiceInterface}
	router := chi.NewRouter()
	router.Route("/v1/iam", func(r chi.Router) {
		r.Post("/logout", controller.LogoutTenantUser)
	})
	router.With(middleware.TokenSessionAuthGuard).Get("/protected", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	send := func(method, path, token string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	laptop, tablet := ksuid.New().String(), ksuid.New().String()
	for _, token := range []string{laptop, tablet} {
		require.NoError(t, command.SetTokenSession(t.Context(), iamServiceTypes.SetTokenSession{
			SessionID: token, TenantID: "tenant-a", UserID: "user-a", Role: iamEntity.UserRole,
		}))
		require.Equal(t, http.StatusNoContent, send(http.MethodGet, "/protected", token).Code)
	}

	response := send(http.MethodPost, "/v1/iam/logout", laptop)

	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"success":true`)
	require.NotContains(t, response.Body.String(), laptop)
	require.Equal(t, http.StatusUnauthorized, send(http.MethodGet, "/protected", laptop).Code)
	require.Equal(t, http.StatusUnauthorized, send(http.MethodPost, "/v1/iam/logout", laptop).Code)
	require.Equal(t, http.StatusNoContent, send(http.MethodGet, "/protected", tablet).Code)
}
