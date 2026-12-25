package redis

import (
	"crypto/tls"
	"errors"
	"fmt"
	"sync"
	"time"

	db "github.com/go-redis/redis"

	"api-pacs/infrastructures/database/redis/types"
)

var incrementWithExpiryScript = db.NewScript(`
local count = redis.call("INCR", KEYS[1])
if count == 1 then
  redis.call("PEXPIRE", KEYS[1], ARGV[1])
end
return {tonumber(count), redis.call("PTTL", KEYS[1])}
`)

var getCounterWithExpiryScript = db.NewScript(`
local count = redis.call("GET", KEYS[1])
if not count then
  return {0, -2}
end
return {tonumber(count), redis.call("PTTL", KEYS[1])}
`)

// setIfCurrentScript returns a types.KeyResult.
var setIfCurrentScript = db.NewScript(`
if redis.call("EXISTS", KEYS[3]) == 1 then
  return 2
end
if (redis.call("GET", KEYS[2]) or "0") ~= ARGV[1] then
  return 3
end
if not redis.call("SET", KEYS[1], ARGV[2], "PX", ARGV[3], "NX") then
  return 3
end
return 1
`)

// incrementIntoScript copies the new value of a shared counter to one key.
var incrementIntoScript = db.NewScript(`
local value = redis.call("INCR", KEYS[1])
redis.call("SET", KEYS[2], value)
return value
`)

// ifCurrent is the one rule of ExtendIfCurrent and CheckIfCurrent: it returns a
// types.KeyResult unless every condition holds.
const ifCurrent = `
if redis.call("EXISTS", KEYS[1]) == 0 then
  return 0
end
if redis.call("EXISTS", KEYS[3]) == 1 then
  return 2
end
if (redis.call("GET", KEYS[2]) or "0") ~= ARGV[1] then
  return 3
end
`

// extendIfCurrentScript and checkIfCurrentScript return a types.KeyResult.
var (
	extendIfCurrentScript = db.NewScript(ifCurrent + `
redis.call("PEXPIRE", KEYS[1], ARGV[2])
return 1
`)
	checkIfCurrentScript = db.NewScript(ifCurrent + `return 1`)
)

var getAndDeleteScript = db.NewScript(`
local value = redis.call("GET", KEYS[1])
if value then
  redis.call("DEL", KEYS[1])
end
return value
`)

var deleteIfValueMatchesScript = db.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0
`)

// RedisDBHandler handles the methods for the redis database
type RedisDBHandler struct {
	rw     sync.RWMutex
	Client *db.Client
}

// Connect to redis instance
func (r *RedisDBHandler) Connect(address string, password string, dbIndex int) (string, error) {
	opt := &db.Options{
		Addr:     address,
		Password: password, // no password set
		DB:       dbIndex,  // use default DB
	}

	// check for tls based urls
	if len(address) > 30 {
		opt.TLSConfig = &tls.Config{}
	}

	r.Client = db.NewClient(opt)

	// basic test connection in go-redis
	pong, err := r.Client.Ping().Result()
	if err != nil {
		return "", err
	}

	return pong, nil
}

// Delete a value by key
func (r *RedisDBHandler) Delete(key string) error {
	r.rw.Lock()
	defer r.rw.Unlock()

	err := r.Client.Del(key).Err()

	return err
}

// Flush flushes entire selected database
func (r *RedisDBHandler) Flush() {
	r.rw.Lock()
	defer r.rw.Unlock()

	r.Client.FlushDB()
}

// Get the value stored using a specified key (case-sensitive)
func (r *RedisDBHandler) Get(key string) (string, error) {
	r.rw.RLock()
	defer r.rw.RUnlock()

	val, err := r.Client.Get(key).Result()
	if err == db.Nil {
		return "", errors.New("empty")
	} else if err != nil {
		return "", err
	}

	return val, nil
}

// IncrementInto atomically adds one to the counter at counterKey and stores the
// new value at key. Neither expires.
func (r *RedisDBHandler) IncrementInto(counterKey, key string) (int64, error) {
	r.rw.Lock()
	defer r.rw.Unlock()

	return incrementIntoScript.Run(r.Client, []string{counterKey, key}).Int64()
}

// ExtendIfCurrent resets the expiry of key in one atomic step, only when key
// still exists, blockingKey does not, and the counter at counterKey (absent
// reads as 0) equals expected. An exp of zero deletes key instead, under the
// same conditions. It never creates key. It runs on every request,
// so it takes the shared lock: the script is already atomic in Redis.
func (r *RedisDBHandler) ExtendIfCurrent(key, counterKey, blockingKey string, expected int64, exp time.Duration) (types.KeyResult, error) {
	r.rw.RLock()
	defer r.rw.RUnlock()

	result, err := extendIfCurrentScript.Run(
		r.Client,
		[]string{key, counterKey, blockingKey},
		expected,
		exp.Milliseconds(),
	).Int()
	if err != nil {
		return types.KeyMissing, err
	}

	return types.KeyResult(result), nil
}

// CheckIfCurrent applies the conditions of ExtendIfCurrent and writes nothing:
// KeyWritten means that every one holds.
func (r *RedisDBHandler) CheckIfCurrent(key, counterKey, blockingKey string, expected int64) (types.KeyResult, error) {
	r.rw.RLock()
	defer r.rw.RUnlock()

	result, err := checkIfCurrentScript.Run(r.Client, []string{key, counterKey, blockingKey}, expected).Int()
	if err != nil {
		return types.KeyMissing, err
	}

	return types.KeyResult(result), nil
}

// IncrementWithExpiry atomically increments a counter and starts its expiry
// window only when the key is first created. It returns the new count and TTL.
func (r *RedisDBHandler) IncrementWithExpiry(key string, expiry time.Duration) (int64, time.Duration, error) {
	r.rw.Lock()
	defer r.rw.Unlock()

	result, err := incrementWithExpiryScript.Run(r.Client, []string{key}, expiry.Milliseconds()).Result()
	if err != nil {
		return 0, 0, err
	}

	values, ok := result.([]interface{})
	if !ok || len(values) != 2 {
		return 0, 0, fmt.Errorf("unexpected increment result: %T", result)
	}

	count, ok := values[0].(int64)
	if !ok {
		return 0, 0, fmt.Errorf("unexpected increment count: %T", values[0])
	}
	ttlMilliseconds, ok := values[1].(int64)
	if !ok {
		return 0, 0, fmt.Errorf("unexpected increment ttl: %T", values[1])
	}

	return count, time.Duration(ttlMilliseconds) * time.Millisecond, nil
}

// GetCounterWithExpiry atomically reads a numeric counter and its remaining TTL.
// A missing key is represented by a zero count and zero TTL.
func (r *RedisDBHandler) GetCounterWithExpiry(key string) (int64, time.Duration, error) {
	r.rw.RLock()
	defer r.rw.RUnlock()

	result, err := getCounterWithExpiryScript.Run(r.Client, []string{key}).Result()
	if err != nil {
		return 0, 0, err
	}

	values, ok := result.([]interface{})
	if !ok || len(values) != 2 {
		return 0, 0, fmt.Errorf("unexpected counter result: %T", result)
	}
	count, ok := values[0].(int64)
	if !ok {
		return 0, 0, fmt.Errorf("unexpected counter value: %T", values[0])
	}
	ttlMilliseconds, ok := values[1].(int64)
	if !ok {
		return 0, 0, fmt.Errorf("unexpected counter ttl: %T", values[1])
	}
	if count == 0 || ttlMilliseconds <= 0 {
		return count, 0, nil
	}

	return count, time.Duration(ttlMilliseconds) * time.Millisecond, nil
}

// Set a key-value pair to redis database (case-sensitive)
func (r *RedisDBHandler) Set(key string, val interface{}, exp time.Duration) error {
	r.rw.Lock()
	defer r.rw.Unlock()

	err := r.Client.Set(key, val, exp).Err()

	return err
}

// SetIfAbsent writes a key only when it does not already exist.
func (r *RedisDBHandler) SetIfAbsent(key string, val interface{}, exp time.Duration) (bool, error) {
	r.rw.Lock()
	defer r.rw.Unlock()

	return r.Client.SetNX(key, val, exp).Result()
}

// DeleteIfValueMatches deletes a key only when it is still owned by val.
func (r *RedisDBHandler) DeleteIfValueMatches(key string, val interface{}) (bool, error) {
	r.rw.Lock()
	defer r.rw.Unlock()

	result, err := deleteIfValueMatchesScript.Run(r.Client, []string{key}, val).Int()
	if err != nil {
		return false, err
	}

	return result == 1, nil
}

// SetIfCurrent creates key in one atomic step, only when key does not exist,
// blockingKey does not either, and the counter at counterKey (absent reads as
// 0) equals expected.
func (r *RedisDBHandler) SetIfCurrent(key, counterKey, blockingKey string, val interface{}, expected int64, exp time.Duration) (types.KeyResult, error) {
	r.rw.Lock()
	defer r.rw.Unlock()

	result, err := setIfCurrentScript.Run(
		r.Client,
		[]string{key, counterKey, blockingKey},
		expected,
		val,
		exp.Milliseconds(),
	).Int()
	if err != nil {
		return types.KeyMissing, err
	}

	return types.KeyResult(result), nil
}

// GetAndDelete reads and deletes key atomically, so a value (a one-time code)
// can be taken only once. found is false when the key does not exist.
func (r *RedisDBHandler) GetAndDelete(key string) (string, bool, error) {
	r.rw.Lock()
	defer r.rw.Unlock()

	result, err := getAndDeleteScript.Run(r.Client, []string{key}).Result()
	if err == db.Nil {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	value, ok := result.(string)
	if !ok {
		return "", false, nil
	}
	return value, true, nil
}
