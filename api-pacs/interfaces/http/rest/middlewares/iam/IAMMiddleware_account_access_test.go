package iam

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	iamApplication "api-pacs/module/iam/application"
	iamEntity "api-pacs/module/iam/domain/entity"
)

type accessGuardQueryService struct {
	iamApplication.IAMQueryServiceInterface
}

func (service *accessGuardQueryService) GetSessionToken(context.Context, string) (iamEntity.TokenSession, error) {
	return iamEntity.TokenSession{TenantID: "tenant-a", UserID: "user-a", Role: iamEntity.UserRole}, nil
}

type accessGuardCommandService struct {
	iamApplication.IAMCommandServiceInterface
	refreshCalls int
	refreshErr   error
}

func (service *accessGuardCommandService) RefreshTokenSession(context.Context, string, iamEntity.TokenSession) error {
	service.refreshCalls++
	return service.refreshErr
}

func TestActiveSessionReachesProtectedAPIAndRefreshesTTL(t *testing.T) {
	command := &accessGuardCommandService{}
	middleware := &IAMMiddleware{
		IAMCommandServiceInterface: command,
		IAMQueryServiceInterface:   &accessGuardQueryService{},
	}
	reached := false
	handler := middleware.TokenSessionAuthGuard(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		reached = true
		require.Equal(t, "tenant-a", request.Context().Value(types.TenantIDCtx))
		require.Equal(t, "user-a", request.Context().Value(types.UserIDCtx))
	}))
	request := httptest.NewRequest(http.MethodGet, "/protected", nil)
	request.Header.Set("Authorization", "Bearer session")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	require.True(t, reached)
	require.Equal(t, 1, command.refreshCalls)
}

func TestEndedSessionCannotReachProtectedRoutes(t *testing.T) {
	command := &accessGuardCommandService{refreshErr: errors.New(apiError.UnauthorizedAccess)}
	middleware := &IAMMiddleware{
		IAMCommandServiceInterface: command,
		IAMQueryServiceInterface:   &accessGuardQueryService{},
	}
	reached := false
	handler := middleware.TokenSessionAuthGuard(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	request := httptest.NewRequest(http.MethodGet, "/protected", nil)
	request.Header.Set("Authorization", "Bearer session")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusUnauthorized, recorder.Code)
	require.False(t, reached)
	require.Equal(t, 1, command.refreshCalls)
}
