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
	err   error
	calls int
}

func (service *accessGuardQueryService) GetSessionToken(context.Context, string) (iamEntity.TokenSession, error) {
	service.calls++
	return iamEntity.TokenSession{TenantID: "tenant-a", UserID: "user-a", Role: iamEntity.UserRole}, service.err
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

// The viewer drops its session on a 401. A session store that cannot answer has
// not refused the session, so the guard answers 503 and still blocks the request.
func TestGuardSeparatesARefusedSessionFromAnUnreadableOne(t *testing.T) {
	for _, c := range []struct {
		name                string
		readErr, refreshErr error
		wantCode            int
		wantError           string
	}{
		{"unknown session", errors.New(apiError.MissingRecord), nil, http.StatusUnauthorized, apiError.UnauthorizedAccess},
		{"ended session", nil, errors.New(apiError.UnauthorizedAccess), http.StatusUnauthorized, apiError.UnauthorizedAccess},
		{"store down on read", errors.New(apiError.DatabaseError), nil, http.StatusServiceUnavailable, apiError.DatabaseError},
		{"store down on refresh", nil, errors.New(apiError.DatabaseError), http.StatusServiceUnavailable, apiError.DatabaseError},
		{"circuit breaker", errors.New("hystrix: max concurrency"), nil, http.StatusServiceUnavailable, apiError.DatabaseError},
	} {
		t.Run(c.name, func(t *testing.T) {
			middleware := &IAMMiddleware{
				IAMCommandServiceInterface: &accessGuardCommandService{refreshErr: c.refreshErr},
				IAMQueryServiceInterface:   &accessGuardQueryService{err: c.readErr},
			}
			reached := false
			handler := middleware.TokenSessionAuthGuard(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
			request := httptest.NewRequest(http.MethodGet, "/protected", nil)
			request.Header.Set("Authorization", "Bearer session")
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			require.False(t, reached)
			require.Equal(t, c.wantCode, recorder.Code)
			require.Contains(t, recorder.Body.String(), `"errorCode":"`+c.wantError+`"`)
		})
	}
}

// Without a token there is no session to check, whether or not the store answers.
func TestGuardRefusesAMissingTokenWithoutTheSessionStore(t *testing.T) {
	for _, header := range []string{"", "Bearer", "Bearer  "} {
		query := &accessGuardQueryService{err: errors.New(apiError.DatabaseError)}
		command := &accessGuardCommandService{}
		middleware := &IAMMiddleware{IAMCommandServiceInterface: command, IAMQueryServiceInterface: query}
		handler := middleware.TokenSessionAuthGuard(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("reached") }))
		request := httptest.NewRequest(http.MethodGet, "/protected", nil)
		request.Header.Set("Authorization", header)
		recorder := httptest.NewRecorder()

		handler.ServeHTTP(recorder, request)

		require.Equal(t, http.StatusUnauthorized, recorder.Code, "header %q", header)
		require.Zero(t, query.calls+command.refreshCalls, "header %q", header)
	}
}
