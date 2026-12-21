package types

import "time"

// ExtendResult is the outcome of ExtendIfCurrent.
type ExtendResult int

const (
	// ExtendMissing: the key does not exist; nothing was written.
	ExtendMissing ExtendResult = 0
	// Extended: the key exists and is current; its expiry was reset.
	Extended ExtendResult = 1
	// ExtendRefused: the key exists but is blocked or outdated; nothing was written.
	ExtendRefused ExtendResult = 2
)

// RedisDBHandlerInterface holds the list of implementable methods for the RedisDBHandler
type RedisDBHandlerInterface interface {
	Delete(key string) error
	DeleteIfValueMatches(key string, val interface{}) (bool, error)
	ExtendIfCurrent(key, counterKey, blockingKey string, expected int64, exp time.Duration) (ExtendResult, error)
	Flush()
	Get(key string) (string, error)
	GetCounterWithExpiry(key string) (int64, time.Duration, error)
	Increment(key string) (int64, error)
	IncrementWithExpiry(key string, expiry time.Duration) (int64, time.Duration, error)
	Set(key string, val interface{}, exp time.Duration) error
	SetIfAbsent(key string, val interface{}, exp time.Duration) (bool, error)
	SetIfKeyAbsent(blockingKey, key string, val interface{}, exp time.Duration) (bool, error)
}
