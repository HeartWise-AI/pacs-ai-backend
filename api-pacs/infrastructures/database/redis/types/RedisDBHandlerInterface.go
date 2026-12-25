package types

import "time"

// KeyResult is the outcome of ExtendIfCurrent, CheckIfCurrent and SetIfCurrent.
type KeyResult int

const (
	// KeyMissing: the key to extend does not exist; nothing was written.
	KeyMissing KeyResult = 0
	// KeyWritten: every condition held and the write was done.
	KeyWritten KeyResult = 1
	// KeyBlocked: the blocking key exists; nothing was written.
	KeyBlocked KeyResult = 2
	// KeyOutdated: the counter moved on, or the key to create is already
	// taken; nothing was written.
	KeyOutdated KeyResult = 3
)

// RedisDBHandlerInterface holds the list of implementable methods for the RedisDBHandler
type RedisDBHandlerInterface interface {
	CheckIfCurrent(key, counterKey, blockingKey string, expected int64) (KeyResult, error)
	Delete(key string) error
	DeleteIfValueMatches(key string, val interface{}) (bool, error)
	ExtendIfCurrent(key, counterKey, blockingKey string, expected int64, exp time.Duration) (KeyResult, error)
	Flush()
	Get(key string) (string, error)
	GetCounterWithExpiry(key string) (int64, time.Duration, error)
	IncrementInto(counterKey, key string) (int64, error)
	IncrementWithExpiry(key string, expiry time.Duration) (int64, time.Duration, error)
	Set(key string, val interface{}, exp time.Duration) error
	SetIfAbsent(key string, val interface{}, exp time.Duration) (bool, error)
	SetIfCurrent(key, counterKey, blockingKey string, val interface{}, expected int64, exp time.Duration) (KeyResult, error)
}
