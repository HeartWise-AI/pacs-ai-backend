package iam

import (
	"context"
	"net/http"
	"os"
	"testing"

	goredis "github.com/go-redis/redis"
	"github.com/segmentio/ksuid"
	"github.com/stretchr/testify/require"

	redisdb "api-pacs/infrastructures/database/redis"
	iamentity "api-pacs/module/iam/domain/entity"
	iamrepo "api-pacs/module/iam/infrastructure/repository"
	iamsvc "api-pacs/module/iam/infrastructure/service"
	iamsvctypes "api-pacs/module/iam/infrastructure/service/types"
)

// interruptedRedis runs afterRead once, right after the guard read a session.
type interruptedRedis struct {
	*redisdb.RedisDBHandler
	sessionID string
	afterRead func()
}

func (redis *interruptedRedis) Get(key string) (string, error) {
	value, err := redis.RedisDBHandler.Get(key)
	if key == redis.sessionID && redis.afterRead != nil {
		run := redis.afterRead
		redis.afterRead = nil
		run()
	}
	return value, err
}

func newRaceGuard(t *testing.T) (*interruptedRedis, *IAMMiddleware, *iamsvc.IAMCommandService, string) {
	t.Helper()
	handler := &redisdb.RedisDBHandler{}
	_, err := handler.Connect("localhost:6379", os.Getenv("REDIS_PASSWORD"), documentedIAMRedisDB)
	require.NoError(t, err)

	redis := &interruptedRedis{RedisDBHandler: handler, sessionID: ksuid.New().String()}
	command := &iamsvc.IAMCommandService{IAMCommandRepositoryInterface: &iamrepo.IAMCommandRepository{RedisDBHandlerInterface: redis}}
	guard := &IAMMiddleware{
		IAMCommandServiceInterface: command,
		IAMQueryServiceInterface: &iamsvc.IAMQueryService{
			IAMQueryRepositoryInterface: &iamrepo.IAMQueryRepository{RedisDBHandlerInterface: redis},
		},
	}
	userID := ksuid.New().String()
	t.Cleanup(func() {
		handler.Client.Del("iam:session-epoch:tenant-race:" + userID)
		_ = handler.Client.Close()
	})
	require.NoError(t, command.SetTokenSession(context.Background(), iamsvctypes.SetTokenSession{
		SessionID: redis.sessionID, TenantID: "tenant-race", UserID: userID, Role: iamentity.UserRole,
	}))
	return redis, guard, command, userID
}

// TestRequestInFlightCannotUndoARevoke is a device that polls while its user
// changes the password: the revoke lands between the guard's read and its
// refresh. The session must be gone for the next request.
func TestRequestInFlightCannotUndoARevoke(t *testing.T) {
	redis, guard, command, userID := newRaceGuard(t)
	redis.afterRead = func() {
		_, err := command.RevokeUserSessions(context.Background(), "tenant-race", userID)
		require.NoError(t, err)
	}

	_, _, _ = roundTrip(t, guard.TokenSessionAuthGuard, redis.sessionID)

	code, _, reached := roundTrip(t, guard.TokenSessionAuthGuard, redis.sessionID)
	require.Equal(t, http.StatusUnauthorized, code, "the revoked session came back")
	require.False(t, reached)
}

// TestRequestInFlightCannotUndoALogout is the same race against a sign-out.
func TestRequestInFlightCannotUndoALogout(t *testing.T) {
	redis, guard, command, _ := newRaceGuard(t)
	redis.afterRead = func() {
		require.NoError(t, command.IAMCommandRepositoryInterface.DeleteTokenSession(redis.sessionID))
	}

	_, _, _ = roundTrip(t, guard.TokenSessionAuthGuard, redis.sessionID)

	code, _, reached := roundTrip(t, guard.TokenSessionAuthGuard, redis.sessionID)
	require.Equal(t, http.StatusUnauthorized, code, "the signed-out session came back")
	require.False(t, reached)
}

// TestLostRedisConnectionIsNotAnEndedSession uses the real repositories: the
// viewer signs out on a 401, and the session is still valid here.
func TestLostRedisConnectionIsNotAnEndedSession(t *testing.T) {
	redis, guard, _, _ := newRaceGuard(t)
	live := redis.Client
	lost := goredis.NewClient(live.Options())
	require.NoError(t, lost.Close())

	redis.Client = lost
	code, _, reached := roundTrip(t, guard.TokenSessionAuthGuard, redis.sessionID)
	redis.Client = live
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.False(t, reached)

	code, _, _ = roundTrip(t, guard.TokenSessionAuthGuard, redis.sessionID)
	require.Equal(t, http.StatusOK, code)
}

// TestTokenNamingAnotherKindOfKeyIsRefused: quota sets and hashes share this
// Redis database. Naming one as a token is a forged session, not an outage.
func TestTokenNamingAnotherKindOfKeyIsRefused(t *testing.T) {
	redis, guard, _, _ := newRaceGuard(t)
	key := "test-quota:" + ksuid.New().String()
	require.NoError(t, redis.Client.ZAdd(key, goredis.Z{Score: 1, Member: "reservation"}).Err())
	defer redis.Client.Del(key)

	code, _, reached := roundTrip(t, guard.TokenSessionAuthGuard, key)
	require.Equal(t, http.StatusUnauthorized, code)
	require.False(t, reached)
}

// The guard runs on every request and every DICOMweb frame.
func TestGuardCostsTwoRedisRoundTrips(t *testing.T) {
	redis, guard, _, _ := newRaceGuard(t)
	code, _, _ := roundTrip(t, guard.TokenSessionAuthGuard, redis.sessionID) // loads the script
	require.Equal(t, http.StatusOK, code)

	var commands []string
	redis.Client.WrapProcess(func(next func(goredis.Cmder) error) func(goredis.Cmder) error {
		return func(command goredis.Cmder) error {
			commands = append(commands, command.Name())
			return next(command)
		}
	})
	code, _, _ = roundTrip(t, guard.TokenSessionAuthGuard, redis.sessionID)

	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{"get", "evalsha"}, commands)
}
