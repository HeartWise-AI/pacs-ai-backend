package repository

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	redisTypes "api-pacs/infrastructures/database/redis/types"
	apiError "api-pacs/internal/errors"
	repositoryTypes "api-pacs/module/iam/infrastructure/repository/types"
)

type sessionRevocationRedis struct {
	redisTypes.RedisDBHandlerInterface
	values            map[string]string
	blocked           bool
	blockingKey       string
	writtenKey        string
	setIfAbsentResult bool
	setIfAbsentKey    string
}

func (redis *sessionRevocationRedis) SetIfAbsent(key string, _ interface{}, _ time.Duration) (bool, error) {
	redis.setIfAbsentKey = key
	return redis.setIfAbsentResult, nil
}

func (redis *sessionRevocationRedis) Get(key string) (string, error) {
	value, ok := redis.values[key]
	if !ok {
		return "", errors.New("empty")
	}
	return value, nil
}

func (redis *sessionRevocationRedis) SetIfKeyAbsent(blockingKey, key string, _ interface{}, _ time.Duration) (bool, error) {
	redis.blockingKey = blockingKey
	redis.writtenKey = key
	return !redis.blocked, nil
}

func TestSetTokenSessionCannotWriteThroughSuspensionMarker(t *testing.T) {
	redis := &sessionRevocationRedis{blocked: true}
	repository := &IAMCommandRepository{RedisDBHandlerInterface: redis}

	err := repository.SetTokenSession(repositoryTypes.SetTokenSession{
		SessionID: "session-a", TenantID: "tenant-a", UserID: "user-a", Role: "USER", ExpireTimeInSeconds: 900,
	})

	require.EqualError(t, err, apiError.AccountSuspended)
	require.Equal(t, "iam:suspended:tenant-a:user-a", redis.blockingKey)
	require.Equal(t, "session-a", redis.writtenKey)
}

func TestSetUserSuspendedReportsWhetherItCreatedMarker(t *testing.T) {
	for name, created := range map[string]bool{"new marker": true, "existing marker": false} {
		t.Run(name, func(t *testing.T) {
			redis := &sessionRevocationRedis{setIfAbsentResult: created}
			repository := &IAMCommandRepository{RedisDBHandlerInterface: redis}

			actual, err := repository.SetUserSuspended("tenant-a", "user-a")

			require.NoError(t, err)
			require.Equal(t, created, actual)
			require.Equal(t, "iam:suspended:tenant-a:user-a", redis.setIfAbsentKey)
		})
	}
}

func TestSetTokenSessionWritesWhenUserIsActive(t *testing.T) {
	redis := &sessionRevocationRedis{}
	repository := &IAMCommandRepository{RedisDBHandlerInterface: redis}

	err := repository.SetTokenSession(repositoryTypes.SetTokenSession{
		SessionID: "session-a", TenantID: "tenant-a", UserID: "user-a", Role: "USER", ExpireTimeInSeconds: 900,
	})

	require.NoError(t, err)
	require.Equal(t, "iam:suspended:tenant-a:user-a", redis.blockingKey)
	require.Equal(t, "session-a", redis.writtenKey)
}
