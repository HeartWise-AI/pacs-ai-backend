package rest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	goredis "github.com/go-redis/redis"
	"github.com/segmentio/ksuid"
	"github.com/stretchr/testify/require"

	redisDB "api-pacs/infrastructures/database/redis"
	identityTypes "api-pacs/infrastructures/providers/api/identitytoolkit/types"
	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	iamApplication "api-pacs/module/iam/application"
	iamEntity "api-pacs/module/iam/domain/entity"
	iamRepository "api-pacs/module/iam/infrastructure/repository"
	iamService "api-pacs/module/iam/infrastructure/service"
	iamServiceTypes "api-pacs/module/iam/infrastructure/service/types"
	iamRest "api-pacs/module/iam/interfaces/http/rest"
	userApplication "api-pacs/module/user/application"
	userRepository "api-pacs/module/user/domain/repository"
	userRepositoryTypes "api-pacs/module/user/infrastructure/repository/types"
	userService "api-pacs/module/user/infrastructure/service"
	userServiceTypes "api-pacs/module/user/infrastructure/service/types"
	userRest "api-pacs/module/user/interfaces/http/rest"
)

const raceEmail = "user@example.com"

// raceHarness runs the real IAM and user services on the isolated Redis of the
// unit test job. Its hooks revoke at a chosen moment of a sign-in.
type raceHarness struct {
	tenantID, userID string
	redis            *redisDB.RedisDBHandler
	iam, other       *iamService.IAMCommandService
	query            *iamService.IAMQueryService
	users            *userService.UserCommandService
	guard            *iamMiddleware.IAMMiddleware
	protection       *raceProtection
	role             string

	afterPasswordCheck, atProfileRead, atPasswordWrite func()
}

func newRaceHarness(t *testing.T) *raceHarness {
	t.Helper()
	harness := &raceHarness{
		tenantID: ksuid.New().String(), userID: ksuid.New().String(), role: iamEntity.UserRole,
		redis: &redisDB.RedisDBHandler{}, protection: &raceProtection{},
	}
	_, err := harness.redis.Connect("localhost:6379", os.Getenv("REDIS_PASSWORD"), 1)
	require.NoError(t, err)
	// The other request revokes over its own connection.
	other := &redisDB.RedisDBHandler{}
	_, err = other.Connect("localhost:6379", os.Getenv("REDIS_PASSWORD"), 1)
	require.NoError(t, err)
	harness.other = &iamService.IAMCommandService{
		IAMCommandRepositoryInterface: &iamRepository.IAMCommandRepository{RedisDBHandlerInterface: other},
	}
	t.Cleanup(func() {
		_ = other.Client.Close()
		harness.redis.Client.Del("iam:session-epoch:" + harness.tenantID + ":" + harness.userID)
		_ = harness.redis.Client.Close()
	})
	harness.iam = &iamService.IAMCommandService{
		IAMCommandRepositoryInterface:  &iamRepository.IAMCommandRepository{RedisDBHandlerInterface: harness.redis},
		UserQueryServiceInterface:      raceProfiles{harness: harness},
		TenantIDTokenVerifierInterface: loginAuditVerifier{userID: harness.userID},
		IdentityToolkitAPIInterface:    raceIdentity{harness: harness},
		LoginAbuseProtectionInterface:  harness.protection,
	}
	harness.query = &iamService.IAMQueryService{
		IAMQueryRepositoryInterface: &iamRepository.IAMQueryRepository{RedisDBHandlerInterface: harness.redis},
	}
	harness.users = &userService.UserCommandService{
		UserCommandRepositoryInterface: raceAccounts{harness: harness},
		UserQueryRepositoryInterface:   raceAccounts{harness: harness},
		IAMCommandServiceInterface:     harness.iam,
	}
	harness.guard = &iamMiddleware.IAMMiddleware{IAMCommandServiceInterface: harness.iam, IAMQueryServiceInterface: harness.query}
	return harness
}

func (harness *raceHarness) revoke() {
	harness.other.RevokeUserSessions(context.Background(), harness.tenantID, harness.userID)
}

// afterNextRevoke runs run once, right after Redis applied the next revoke.
func (harness *raceHarness) afterNextRevoke(run func()) {
	key := "iam:session-epoch:" + harness.tenantID + ":" + harness.userID
	done := false
	harness.redis.Client.WrapProcess(func(next func(goredis.Cmder) error) func(goredis.Cmder) error {
		return func(command goredis.Cmder) error {
			err := next(command)
			if !done && err == nil && command.Name() != "get" && strings.Contains(fmt.Sprint(command.Args()...), key) {
				done = true
				run()
			}
			return err
		}
	})
}

func (harness *raceHarness) login() (string, error) {
	return harness.iam.LoginTenantUser(context.Background(), iamServiceTypes.LoginTenantUser{
		TenantID: harness.tenantID, Email: raceEmail, Password: "placeholder-password", ClientIP: "203.0.113.10",
	})
}

func (harness *raceHarness) changePassword() (string, error) {
	return harness.users.UpdateTenantUserPassword(context.Background(), userServiceTypes.UpdateTenantUserPassword{
		ID: harness.userID, TenantID: harness.tenantID,
		CurrentPassword: "placeholder-password", NewPassword: "placeholder-replacement", ClientIP: "203.0.113.10",
	})
}

func (harness *raceHarness) status(token string) int {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	harness.guard.TokenSessionAuthGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(recorder, request)
	return recorder.Code
}

// A second revoke (another password change, a role change) lands between the
// revoke of a password change and the session that change issues.
func TestPasswordChangeSessionDoesNotSurviveALaterRevoke(t *testing.T) {
	harness := newRaceHarness(t)
	harness.afterNextRevoke(harness.revoke)

	token, err := harness.changePassword()

	require.Equal(t, http.StatusUnauthorized, harness.status(token), "the session survived a revoke that came after its own")
	require.Error(t, err)
}

// 403 would tell the user that the current password was wrong.
func TestPasswordChangeLostToARevokeAsksToSignInAgain(t *testing.T) {
	harness := newRaceHarness(t)
	token, err := harness.login()
	require.NoError(t, err)
	controller := userRest.UserCommandController{UserCommandServiceInterface: harness.users}
	handler := harness.guard.TokenSessionAuthGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		harness.afterNextRevoke(harness.revoke)
		controller.UpdateTenantUserPassword(w, r)
	}))
	request := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(
		`{"currentPassword":"placeholder-password","newPassword":"placeholder-replacement"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusUnauthorized, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), "sign in again")
}

func TestPasswordChangeSessionCarriesTheCurrentRole(t *testing.T) {
	harness := newRaceHarness(t)
	harness.role = iamEntity.AdminRole
	harness.atPasswordWrite = func() {
		harness.role = iamEntity.UserRole
		harness.revoke()
	}

	token, err := harness.changePassword()

	require.NoError(t, err)
	session, err := harness.query.GetSessionToken(context.Background(), token)
	require.NoError(t, err)
	require.Equal(t, iamEntity.UserRole, session.Role)
	require.Equal(t, http.StatusOK, harness.status(token))
}

// The old password is accepted, then the user changes it, then the sign-in
// goes on: it must not end up with a session.
func TestSignInWithTheOldPasswordDoesNotSurviveThePasswordChange(t *testing.T) {
	harness := newRaceHarness(t)
	harness.afterPasswordCheck = harness.revoke

	token, err := harness.login()

	require.Equal(t, http.StatusUnauthorized, harness.status(token), "the replaced password still opened a session")
	require.Error(t, err)
	require.Zero(t, harness.protection.resets)
}

// A sign-in that lost against a revoke must say so, not return a dead token.
func TestSignInRevokedBeforeItsSessionIsWrittenFails(t *testing.T) {
	harness := newRaceHarness(t)
	harness.atProfileRead = harness.revoke

	_, err := harness.login()

	require.Error(t, err)
	require.Zero(t, harness.protection.resets, "a refused sign-in cleared the failure counters")
}

func TestSignInWorksAfterEarlierRevokes(t *testing.T) {
	harness := newRaceHarness(t)
	harness.revoke()
	harness.revoke()

	token, err := harness.login()

	require.NoError(t, err)
	require.Equal(t, http.StatusOK, harness.status(token))
	token, err = harness.changePassword()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, harness.status(token))
}

func (harness *raceHarness) logout(token string) int {
	controller := iamRest.IAMCommandController{IAMCommandServiceInterface: harness.iam, IAMQueryServiceInterface: harness.query}
	router := chi.NewRouter()
	router.Post("/logout", controller.LogoutTenantUser)
	request := httptest.NewRequest(http.MethodPost, "/logout", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder.Code
}

// 401 means "already signed out". While the store is down that is not known.
func TestLogoutDuringAStoreOutageIsNotAnsweredAsSignedOut(t *testing.T) {
	harness := newRaceHarness(t)
	token, err := harness.login()
	require.NoError(t, err)
	require.NoError(t, harness.redis.Client.Close())
	require.Equal(t, http.StatusServiceUnavailable, harness.logout(token))
	require.Equal(t, http.StatusUnauthorized, harness.logout(""), "no token, no session to end")

	_, err = harness.redis.Connect("localhost:6379", os.Getenv("REDIS_PASSWORD"), 1)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, harness.logout(token))
	require.Equal(t, http.StatusUnauthorized, harness.logout(token))
}

func TestFailedLogoutDoesNotExtendTheSession(t *testing.T) {
	harness := newRaceHarness(t)
	token, err := harness.login()
	require.NoError(t, err)
	client := harness.redis.Client
	require.NoError(t, client.Expire(token, 15*time.Second).Err())
	client.WrapProcess(func(next func(goredis.Cmder) error) func(goredis.Cmder) error {
		return func(command goredis.Cmder) error {
			// The delete is DEL, or the session script with an expiry of zero.
			args := command.Args()
			if command.Name() == "del" || fmt.Sprint(args[len(args)-1]) == "0" {
				_ = client.Close()
			}
			return next(command)
		}
	})

	require.Equal(t, http.StatusServiceUnavailable, harness.logout(token))
	_, err = harness.redis.Connect("localhost:6379", os.Getenv("REDIS_PASSWORD"), 1)
	require.NoError(t, err)
	left := harness.redis.Client.TTL(token).Val()
	require.Positive(t, left)
	require.LessOrEqual(t, left, 15*time.Second, "the failed sign-out extended the session")
}

func TestLogoutOfARevokedOrUnknownSessionIsUnauthorized(t *testing.T) {
	harness := newRaceHarness(t)
	token, err := harness.login()
	require.NoError(t, err)
	harness.revoke()

	require.Equal(t, http.StatusUnauthorized, harness.logout(token))
	require.Equal(t, http.StatusUnauthorized, harness.logout("unknown"))
	require.Equal(t, http.StatusUnauthorized, harness.logout(""))
	// A bearer that names another kind of key is unknown too.
	require.Equal(t, http.StatusUnauthorized, harness.logout("iam:session-epoch:"+harness.tenantID+":"+harness.userID))
}

type raceIdentity struct {
	identityTypes.IdentityToolkitAPIInterface
	harness *raceHarness
}

func (identity raceIdentity) SignInWithPassword(context.Context, identityTypes.SignInWithPasswordRequest) (identityTypes.SignInWithPasswordResponse, error) {
	if identity.harness.afterPasswordCheck != nil {
		identity.harness.afterPasswordCheck()
	}
	return identityTypes.SignInWithPasswordResponse{IDToken: "placeholder-id-token", LocalID: identity.harness.userID, Email: raceEmail}, nil
}

type raceProfiles struct {
	userApplication.UserQueryServiceInterface
	harness *raceHarness
}

func (profiles raceProfiles) GetTenantUserByID(context.Context, string, string) (userServiceTypes.GetTenantUser, error) {
	if profiles.harness.atProfileRead != nil {
		profiles.harness.atProfileRead()
	}
	return userServiceTypes.GetTenantUser{
		ID: profiles.harness.userID, TenantID: profiles.harness.tenantID, Email: raceEmail,
		Role: profiles.harness.role, AccessState: "ACTIVE", IsEmailVerified: true,
	}, nil
}

type raceAccounts struct {
	userRepository.UserCommandRepositoryInterface
	userRepository.UserQueryRepositoryInterface
	harness *raceHarness
}

func (accounts raceAccounts) SelectTenantUserByID(context.Context, string, string) (userRepositoryTypes.GetTenantUser, error) {
	return userRepositoryTypes.GetTenantUser{
		ID: accounts.harness.userID, TenantID: accounts.harness.tenantID, Email: raceEmail, Role: accounts.harness.role,
	}, nil
}

func (accounts raceAccounts) UpdateTenantUserPassword(context.Context, userRepositoryTypes.UpdateTenantUserPassword) error {
	if accounts.harness.atPasswordWrite != nil {
		accounts.harness.atPasswordWrite()
	}
	return nil
}

type raceProtection struct {
	iamApplication.LoginAbuseProtectionInterface
	resets int
}

func (*raceProtection) EvaluateLoginAttempt(context.Context, iamServiceTypes.LoginAbuseSignals) (iamServiceTypes.LoginProtectionDecision, error) {
	return iamServiceTypes.LoginProtectionDecision{}, nil
}

func (protection *raceProtection) ResetAccountFailures(context.Context, iamServiceTypes.LoginAbuseSignals) error {
	protection.resets++
	return nil
}
