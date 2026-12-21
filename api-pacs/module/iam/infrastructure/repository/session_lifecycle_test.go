package repository

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/segmentio/ksuid"
	"github.com/stretchr/testify/require"

	redisdb "api-pacs/infrastructures/database/redis"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/iam/domain/entity"
	repositoryTypes "api-pacs/module/iam/infrastructure/repository/types"
)

const lifecycleTenant = "tenant-lifecycle"

type sessionLifecycle struct {
	redis   *redisdb.RedisDBHandler
	command *IAMCommandRepository
	query   *IAMQueryRepository
}

// newSessionLifecycle uses the isolated Redis the unit test job starts,
// because the scripts are what is under test.
func newSessionLifecycle(t *testing.T) sessionLifecycle {
	t.Helper()
	handler := &redisdb.RedisDBHandler{}
	_, err := handler.Connect("localhost:6379", "", 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handler.Client.Close() })
	return sessionLifecycle{
		redis:   handler,
		command: &IAMCommandRepository{RedisDBHandlerInterface: handler},
		query:   &IAMQueryRepository{RedisDBHandlerInterface: handler},
	}
}

func (lifecycle sessionLifecycle) issue(t *testing.T, userID string) string {
	t.Helper()
	sessionID := ksuid.New().String()
	require.NoError(t, lifecycle.command.SetTokenSession(sessionData(sessionID, userID)))
	return sessionID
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

func sessionData(sessionID, userID string) repositoryTypes.SetTokenSession {
	return repositoryTypes.SetTokenSession{
		SessionID: sessionID, TenantID: lifecycleTenant, UserID: userID, Role: entity.UserRole,
		ExpireTimeInSeconds: entity.ExpireTimeInSeconds,
	}
}

// TestSessionTransitions drives Redis from every state towards every state. A
// move in the table lands there; any other move never yields a usable session.
func TestSessionTransitions(t *testing.T) {
	allowed := map[[2]entity.SessionState]bool{
		{entity.SessionNone, entity.SessionActive}:    true,
		{entity.SessionActive, entity.SessionActive}:  true,
		{entity.SessionActive, entity.SessionExpired}: true,
		{entity.SessionActive, entity.SessionRevoked}: true,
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
				session := entity.TokenSession{TenantID: lifecycleTenant, UserID: userID}
				if from != entity.SessionNone {
					sessionID = lifecycle.issue(t, userID)
					session = lifecycle.read(t, sessionID)
				}
				switch from {
				case entity.SessionExpired:
					lifecycle.lapse(t, sessionID)
				case entity.SessionRevoked:
					require.NoError(t, lifecycle.command.RevokeUserSessions(lifecycleTenant, userID))
				}

				switch to {
				case entity.SessionActive:
					if from == entity.SessionNone {
						require.NoError(t, lifecycle.command.SetTokenSession(sessionData(sessionID, userID)))
					}
				case entity.SessionExpired:
					lifecycle.lapse(t, sessionID)
				case entity.SessionRevoked:
					require.NoError(t, lifecycle.command.RevokeUserSessions(lifecycleTenant, userID))
				}

				state := lifecycle.refresh(t, sessionID, session)
				if from.CanBecome(to) {
					require.Equal(t, to, state)
				} else {
					require.NotEqual(t, entity.SessionActive, state)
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
		require.NoError(t, lifecycle.redis.Delete(sessionID)) // revoke
		_, err = lifecycle.redis.SetIfKeyAbsent(userSuspensionKey(lifecycleTenant, userID), sessionID, record, time.Minute)
		require.NoError(t, err)

		require.EqualValues(t, 1, lifecycle.redis.Client.Exists(sessionID).Val())
	})

	for name, end := range map[string]func(lifecycle sessionLifecycle, sessionID, userID string) error{
		"revoke": func(lifecycle sessionLifecycle, _, userID string) error {
			return lifecycle.command.RevokeUserSessions(lifecycleTenant, userID)
		},
		"logout": func(lifecycle sessionLifecycle, sessionID, _ string) error {
			return lifecycle.command.DeleteTokenSession(sessionID)
		},
		"suspension": func(lifecycle sessionLifecycle, _, userID string) error {
			_, err := lifecycle.command.SetUserSuspended(lifecycleTenant, userID)
			return err
		},
	} {
		t.Run(name+" holds", func(t *testing.T) {
			lifecycle := newSessionLifecycle(t)
			userID := ksuid.New().String()
			sessionID := lifecycle.issue(t, userID)
			session := lifecycle.read(t, sessionID)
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

	require.NoError(t, lifecycle.command.RevokeUserSessions(lifecycleTenant, userID))

	require.Equal(t, entity.SessionRevoked, lifecycle.refresh(t, first, lifecycle.read(t, first)))
	require.Equal(t, entity.SessionRevoked, lifecycle.refresh(t, second, lifecycle.read(t, second)))
	require.Equal(t, entity.SessionActive, lifecycle.refresh(t, other, lifecycle.read(t, other)))
	// Password change signs the user in again right after the revoke.
	fresh := lifecycle.issue(t, userID)
	require.Equal(t, entity.SessionActive, lifecycle.refresh(t, fresh, lifecycle.read(t, fresh)))
}

// A sign-in that checked the account before a revoke, and writes its session
// after it, must not leave a working session behind.
func TestRevokeDuringSignInEndsTheNewSession(t *testing.T) {
	lifecycle := newSessionLifecycle(t)
	userID, sessionID := ksuid.New().String(), ksuid.New().String()
	epoch, err := lifecycle.command.GetUserSessionEpoch(lifecycleTenant, userID)
	require.NoError(t, err)

	require.NoError(t, lifecycle.command.RevokeUserSessions(lifecycleTenant, userID))
	data := sessionData(sessionID, userID)
	data.Epoch = &epoch
	require.NoError(t, lifecycle.command.SetTokenSession(data))

	require.Equal(t, entity.SessionRevoked, lifecycle.refresh(t, sessionID, lifecycle.read(t, sessionID)))
}

// A session written by the release before session epochs has no epoch field and
// a signature without one. A deploy must not sign its user out.
func TestSessionWrittenBeforeEpochsStaysValidUntilRevoked(t *testing.T) {
	lifecycle := newSessionLifecycle(t)
	userID, sessionID := ksuid.New().String(), ksuid.New().String()
	mac := hmac.New(sha256.New, sessionSigningKey())
	var number [8]byte
	for _, field := range []string{sessionID, lifecycleTenant, userID, entity.UserRole} {
		binary.BigEndian.PutUint64(number[:], uint64(len(field)))
		mac.Write(number[:])
		mac.Write([]byte(field))
	}
	binary.BigEndian.PutUint64(number[:], uint64(entity.SessionGeneration))
	mac.Write(number[:])
	record, err := json.Marshal(map[string]any{
		"tenantId": lifecycleTenant, "userId": userID, "role": entity.UserRole,
		"generation": entity.SessionGeneration, "signature": base64.RawURLEncoding.EncodeToString(mac.Sum(nil)),
	})
	require.NoError(t, err)
	require.NoError(t, lifecycle.redis.Set(sessionID, record, time.Minute))

	require.Equal(t, entity.SessionActive, lifecycle.refresh(t, sessionID, lifecycle.read(t, sessionID)))

	require.NoError(t, lifecycle.command.RevokeUserSessions(lifecycleTenant, userID))
	require.Equal(t, entity.SessionRevoked, lifecycle.refresh(t, sessionID, lifecycle.read(t, sessionID)))
}

func TestSessionEpochIsSigned(t *testing.T) {
	lifecycle := newSessionLifecycle(t)
	userID := ksuid.New().String()
	require.NoError(t, lifecycle.command.RevokeUserSessions(lifecycleTenant, userID))
	sessionID := lifecycle.issue(t, userID)
	session := lifecycle.read(t, sessionID)
	require.EqualValues(t, 1, session.Epoch)

	for _, epoch := range []int64{0, 2} {
		session.Epoch = epoch
		record, err := json.Marshal(session)
		require.NoError(t, err)
		require.NoError(t, lifecycle.redis.Set(sessionID, record, time.Minute))
		_, err = lifecycle.query.GetTokenSession(sessionID)
		require.EqualError(t, err, apiError.MissingRecord)
	}
}
