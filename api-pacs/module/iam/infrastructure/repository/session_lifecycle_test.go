package repository

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/segmentio/ksuid"
	"github.com/stretchr/testify/require"

	redisdb "api-pacs/infrastructures/database/redis"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/iam/domain/entity"
	repositoryTypes "api-pacs/module/iam/infrastructure/repository/types"
)

type sessionLifecycle struct {
	tenant  string
	redis   *redisdb.RedisDBHandler
	command *IAMCommandRepository
	query   *IAMQueryRepository
}

// newSessionLifecycle uses the isolated Redis the unit test job starts,
// because the scripts are what is under test.
func newSessionLifecycle(t *testing.T) sessionLifecycle {
	t.Helper()
	handler := &redisdb.RedisDBHandler{}
	_, err := handler.Connect("localhost:6379", os.Getenv("REDIS_PASSWORD"), 1)
	require.NoError(t, err)
	tenantID := ksuid.New().String()
	t.Cleanup(func() {
		// Epochs and suspension markers never expire. Sessions do.
		keys, _ := handler.Client.Keys("iam:*:" + tenantID + ":*").Result()
		handler.Client.Del(append(keys, "unused")...)
		_ = handler.Client.Close()
	})
	return sessionLifecycle{
		tenant:  tenantID,
		redis:   handler,
		command: &IAMCommandRepository{RedisDBHandlerInterface: handler},
		query:   &IAMQueryRepository{RedisDBHandlerInterface: handler},
	}
}

func (lifecycle sessionLifecycle) issue(t *testing.T, userID string) string {
	t.Helper()
	sessionID := ksuid.New().String()
	require.NoError(t, lifecycle.command.SetTokenSession(lifecycle.data(sessionID, userID)))
	return sessionID
}

func (lifecycle sessionLifecycle) revoke(t *testing.T, userID string) int64 {
	t.Helper()
	epoch, err := lifecycle.command.RevokeUserSessions(lifecycle.tenant, userID)
	require.NoError(t, err)
	return epoch
}

func (lifecycle sessionLifecycle) read(t *testing.T, sessionID string) entity.TokenSession {
	t.Helper()
	session, err := lifecycle.query.GetTokenSession(sessionID)
	require.NoError(t, err)
	return session
}

func (lifecycle sessionLifecycle) refresh(t *testing.T, sessionID string, session entity.TokenSession) entity.SessionState {
	t.Helper()
	state, err := lifecycle.command.RefreshTokenSession(sessionID, session)
	require.NoError(t, err)
	return state
}

func (lifecycle sessionLifecycle) lapse(t *testing.T, sessionID string) {
	t.Helper()
	require.NoError(t, lifecycle.redis.Client.PExpire(sessionID, time.Millisecond).Err())
	require.Eventually(t, func() bool {
		return lifecycle.redis.Client.Exists(sessionID).Val() == 0
	}, time.Second, time.Millisecond)
}

func (lifecycle sessionLifecycle) data(sessionID, userID string) repositoryTypes.SetTokenSession {
	return repositoryTypes.SetTokenSession{
		SessionID: sessionID, TenantID: lifecycle.tenant, UserID: userID, Role: entity.UserRole,
		ExpireTimeInSeconds: entity.ExpireTimeInSeconds,
	}
}

// TestSessionTransitions drives Redis from every state towards every state. A
// move in the table lands there; any other move leaves the state as it was. A
// token that was never issued reads as expired: Redis holds neither.
func TestSessionTransitions(t *testing.T) {
	allowed := map[[2]entity.SessionState]bool{
		{entity.SessionNone, entity.SessionActive}:    true,
		{entity.SessionActive, entity.SessionActive}:  true,
		{entity.SessionActive, entity.SessionExpired}: true,
		{entity.SessionActive, entity.SessionRevoked}: true,
		// The expiry of a revoked record lapses and Redis drops it.
		{entity.SessionRevoked, entity.SessionExpired}: true,
	}
	for _, from := range entity.SessionStates {
		for _, to := range entity.SessionStates {
			t.Run(fmt.Sprintf("%s to %s", from, to), func(t *testing.T) {
				require.Equal(t, allowed[[2]entity.SessionState{from, to}], from.CanBecome(to))
				if to == entity.SessionNone {
					return // no operation un-issues a session
				}

				lifecycle := newSessionLifecycle(t)
				userID := ksuid.New().String()
				sessionID := ksuid.New().String()
				session := entity.TokenSession{TenantID: lifecycle.tenant, UserID: userID}
				if from != entity.SessionNone {
					sessionID = lifecycle.issue(t, userID)
					session = lifecycle.read(t, sessionID)
				}
				switch from {
				case entity.SessionExpired:
					lifecycle.lapse(t, sessionID)
				case entity.SessionRevoked:
					lifecycle.revoke(t, userID)
				}

				before := from
				if from == entity.SessionNone {
					before = entity.SessionExpired
				}

				switch to {
				case entity.SessionActive:
					err := lifecycle.command.SetTokenSession(lifecycle.data(sessionID, userID))
					switch from {
					case entity.SessionNone:
						require.NoError(t, err)
					case entity.SessionActive, entity.SessionRevoked:
						require.EqualError(t, err, apiError.SessionRevoked, "a token was issued twice")
					case entity.SessionExpired:
						// Redis forgot the token; that IDs are never reused is
						// the caller's part (a fresh random ID per sign-in).
						require.NoError(t, err)
						return
					}
				case entity.SessionExpired:
					if from == entity.SessionActive || from == entity.SessionRevoked {
						lifecycle.lapse(t, sessionID)
					}
				case entity.SessionRevoked:
					lifecycle.revoke(t, userID)
				}

				state := lifecycle.refresh(t, sessionID, session)
				if from.CanBecome(to) {
					require.Equal(t, to, state)
				} else {
					require.Equal(t, before, state)
				}
			})
		}
	}
}

// TestRevokeBetweenReadAndRefresh is the race of a polling device and a
// password change. The first case replays the steps the guard and the revoke
// took before session epochs, to show that they bring the session back.
func TestRevokeBetweenReadAndRefresh(t *testing.T) {
	t.Run("read then rewrite brings the session back", func(t *testing.T) {
		lifecycle := newSessionLifecycle(t)
		userID := ksuid.New().String()
		sessionID := lifecycle.issue(t, userID)

		record, err := lifecycle.redis.Get(sessionID)
		require.NoError(t, err)
		require.NoError(t, lifecycle.redis.Delete(sessionID))                        // revoke
		_, err = lifecycle.redis.Client.Set(sessionID, record, time.Minute).Result() // refresh
		require.NoError(t, err)

		require.EqualValues(t, 1, lifecycle.redis.Client.Exists(sessionID).Val())
	})

	for name, end := range map[string]func(lifecycle sessionLifecycle, sessionID, userID string) error{
		"revoke": func(lifecycle sessionLifecycle, _, userID string) error {
			_, err := lifecycle.command.RevokeUserSessions(lifecycle.tenant, userID)
			return err
		},
		"logout": func(lifecycle sessionLifecycle, sessionID, _ string) error {
			return lifecycle.command.DeleteTokenSession(sessionID)
		},
		"suspension": func(lifecycle sessionLifecycle, _, userID string) error {
			_, err := lifecycle.command.SetUserSuspended(lifecycle.tenant, userID)
			return err
		},
	} {
		t.Run(name+" holds", func(t *testing.T) {
			lifecycle := newSessionLifecycle(t)
			userID := ksuid.New().String()
			sessionID := lifecycle.issue(t, userID)
			session := lifecycle.read(t, sessionID)
			require.NoError(t, lifecycle.redis.Client.Expire(sessionID, time.Minute).Err())
			before := lifecycle.redis.Client.PTTL(sessionID).Val()

			require.NoError(t, end(lifecycle, sessionID, userID))

			require.NotEqual(t, entity.SessionActive, lifecycle.refresh(t, sessionID, session))
			require.LessOrEqual(t, lifecycle.redis.Client.PTTL(sessionID).Val(), before)
			require.NotEqual(t, entity.SessionActive, lifecycle.refresh(t, sessionID, session))
		})
	}
}

func TestRefreshSlidesTheExpiry(t *testing.T) {
	lifecycle := newSessionLifecycle(t)
	sessionID := lifecycle.issue(t, ksuid.New().String())
	require.NoError(t, lifecycle.redis.Client.Expire(sessionID, time.Minute).Err())

	require.Equal(t, entity.SessionActive, lifecycle.refresh(t, sessionID, lifecycle.read(t, sessionID)))

	require.Greater(t, lifecycle.redis.Client.TTL(sessionID).Val(), 14*time.Minute)
}

func TestRevokeEndsEverySessionOfThatUserOnly(t *testing.T) {
	lifecycle := newSessionLifecycle(t)
	userID, otherID := ksuid.New().String(), ksuid.New().String()
	first, second, other := lifecycle.issue(t, userID), lifecycle.issue(t, userID), lifecycle.issue(t, otherID)

	epoch := lifecycle.revoke(t, userID)

	require.Equal(t, entity.SessionRevoked, lifecycle.refresh(t, first, lifecycle.read(t, first)))
	require.Equal(t, entity.SessionRevoked, lifecycle.refresh(t, second, lifecycle.read(t, second)))
	require.Equal(t, entity.SessionActive, lifecycle.refresh(t, other, lifecycle.read(t, other)))
	// Password change signs the user in again right after the revoke.
	fresh := ksuid.New().String()
	data := lifecycle.data(fresh, userID)
	data.Epoch = epoch
	require.NoError(t, lifecycle.command.SetTokenSession(data))
	require.Equal(t, entity.SessionActive, lifecycle.refresh(t, fresh, lifecycle.read(t, fresh)))
}

// A sign-in that checked the account before a revoke, and writes its session
// after it, must not leave a working session behind.
func TestRevokeDuringSignInRefusesTheNewSession(t *testing.T) {
	lifecycle := newSessionLifecycle(t)
	userID, sessionID := ksuid.New().String(), ksuid.New().String()
	epoch, err := lifecycle.command.GetUserSessionEpoch(lifecycle.tenant, userID)
	require.NoError(t, err)

	lifecycle.revoke(t, userID)
	data := lifecycle.data(sessionID, userID)
	data.Epoch = epoch

	require.EqualError(t, lifecycle.command.SetTokenSession(data), apiError.SessionRevoked)
	require.Zero(t, lifecycle.redis.Client.Exists(sessionID).Val())
}

// A session written by the release before session epochs has no epoch field and
// a signature without one. A deploy must not sign its user out.
func TestSessionWrittenBeforeEpochsStaysValidUntilRevoked(t *testing.T) {
	lifecycle := newSessionLifecycle(t)
	userID, sessionID := ksuid.New().String(), ksuid.New().String()
	mac := hmac.New(sha256.New, sessionSigningKey())
	var number [8]byte
	for _, field := range []string{sessionID, lifecycle.tenant, userID, entity.UserRole} {
		binary.BigEndian.PutUint64(number[:], uint64(len(field)))
		mac.Write(number[:])
		mac.Write([]byte(field))
	}
	binary.BigEndian.PutUint64(number[:], uint64(entity.SessionGeneration))
	mac.Write(number[:])
	record, err := json.Marshal(map[string]any{
		"tenantId": lifecycle.tenant, "userId": userID, "role": entity.UserRole,
		"generation": entity.SessionGeneration, "signature": base64.RawURLEncoding.EncodeToString(mac.Sum(nil)),
	})
	require.NoError(t, err)
	require.NoError(t, lifecycle.redis.Set(sessionID, record, time.Minute))

	require.Equal(t, entity.SessionActive, lifecycle.refresh(t, sessionID, lifecycle.read(t, sessionID)))

	lifecycle.revoke(t, userID)
	require.Equal(t, entity.SessionRevoked, lifecycle.refresh(t, sessionID, lifecycle.read(t, sessionID)))
}

func TestSessionEpochIsSigned(t *testing.T) {
	lifecycle := newSessionLifecycle(t)
	userID := ksuid.New().String()
	current, sessionID := lifecycle.revoke(t, userID), ksuid.New().String()
	data := lifecycle.data(sessionID, userID)
	data.Epoch = current
	require.NoError(t, lifecycle.command.SetTokenSession(data))
	session := lifecycle.read(t, sessionID)
	require.Equal(t, current, session.Epoch)

	for _, epoch := range []int64{0, current + 1} {
		session.Epoch = epoch
		record, err := json.Marshal(session)
		require.NoError(t, err)
		require.NoError(t, lifecycle.redis.Set(sessionID, record, time.Minute))
		_, err = lifecycle.query.GetTokenSession(sessionID)
		require.EqualError(t, err, apiError.MissingRecord)
	}
}
