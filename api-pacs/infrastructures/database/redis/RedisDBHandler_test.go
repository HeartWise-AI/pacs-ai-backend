package redis

import (
	"os"
	"testing"
	"time"

	"api-pacs/infrastructures/database/redis/types"
)

func TestConnection(t *testing.T) {
	db := new(RedisDBHandler)

	res, err := db.Connect("localhost:6379", "", 0)
	if err != nil {
		t.Error(err)
		return
	}

	t.Log(res)
}

func TestWriteRead(t *testing.T) {
	t.Run("write some data", func(t *testing.T) {
		// connect to redis
		db := new(RedisDBHandler)

		_, err := db.Connect("localhost:6379", "", 0)
		if err != nil {
			t.Error(err)
			return
		}

		// write
		err = db.Set("title", "hi", 0)
		if err != nil {
			t.Error(err)
			return
		}

		t.Log("success")
	})

	t.Run("read some data", func(t *testing.T) {
		// connect to redis
		db := new(RedisDBHandler)

		_, err := db.Connect("localhost:6379", "", 0)
		if err != nil {
			t.Error(err)
			return
		}

		// write the key this subtest reads so it can run in isolation
		err = db.Set("title", "hi", 0)
		if err != nil {
			t.Error(err)
			return
		}

		// read
		data, err := db.Get("title")
		if err != nil {
			t.Error(err)
			return
		}

		if data != "hi" {
			t.Errorf("expected %q, got %q", "hi", data)
		}
	})
}

func TestDeleteByKey(t *testing.T) {
	// connect to redis
	db := new(RedisDBHandler)

	_, err := db.Connect("localhost:6379", "", 0)
	if err != nil {
		t.Error(err)
		return
	}

	err = db.Delete("title")
	if err != nil {
		t.Error(err)
		return
	}

	t.Log("successfully deleted")
}

func TestFlushDB(t *testing.T) {
	// connect to redis
	db := new(RedisDBHandler)

	_, err := db.Connect("localhost:6379", "", 0)
	if err != nil {
		t.Error(err)
		return
	}

	db.Flush()
}

func TestIncrementWithExpiry(t *testing.T) {
	db := new(RedisDBHandler)
	_, err := db.Connect("localhost:6379", os.Getenv("REDIS_PASSWORD"), 0)
	if err != nil {
		t.Fatal(err)
	}
	const key = "test:increment-with-expiry"
	requireNoError(t, db.Delete(key))
	t.Cleanup(func() { _ = db.Delete(key) })

	firstCount, firstTTL, err := db.IncrementWithExpiry(key, time.Minute)
	requireNoError(t, err)
	if firstCount != 1 {
		t.Fatalf("expected first count 1, got %d", firstCount)
	}
	if firstTTL <= 0 || firstTTL > time.Minute {
		t.Fatalf("expected a positive TTL no greater than one minute, got %s", firstTTL)
	}

	secondCount, secondTTL, err := db.IncrementWithExpiry(key, time.Minute)
	requireNoError(t, err)
	if secondCount != 2 {
		t.Fatalf("expected second count 2, got %d", secondCount)
	}
	if secondTTL <= 0 || secondTTL > firstTTL {
		t.Fatalf("expected the original expiry window to be preserved, got first=%s second=%s", firstTTL, secondTTL)
	}
}

func TestGetCounterWithExpiry(t *testing.T) {
	db := new(RedisDBHandler)
	_, err := db.Connect("localhost:6379", os.Getenv("REDIS_PASSWORD"), 0)
	if err != nil {
		t.Fatal(err)
	}
	const key = "test:get-counter-with-expiry"
	requireNoError(t, db.Delete(key))
	t.Cleanup(func() { _ = db.Delete(key) })

	count, ttl, err := db.GetCounterWithExpiry(key)
	requireNoError(t, err)
	if count != 0 || ttl != 0 {
		t.Fatalf("expected a missing counter to return zero values, got count=%d ttl=%s", count, ttl)
	}

	_, _, err = db.IncrementWithExpiry(key, time.Minute)
	requireNoError(t, err)
	count, ttl, err = db.GetCounterWithExpiry(key)
	requireNoError(t, err)
	if count != 1 {
		t.Fatalf("expected count 1, got %d", count)
	}
	if ttl <= 0 || ttl > time.Minute {
		t.Fatalf("expected a positive TTL no greater than one minute, got %s", ttl)
	}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestGetAndDeleteTakesAValueOnce(t *testing.T) {
	db := new(RedisDBHandler)
	if _, err := db.Connect("localhost:6379", "", 0); err != nil {
		t.Error(err)
		return
	}
	if err := db.Set("handoff-test-key", "value", time.Minute); err != nil {
		t.Fatal(err)
	}
	value, found, err := db.GetAndDelete("handoff-test-key")
	if err != nil || !found || value != "value" {
		t.Fatalf("first take = %q %v %v", value, found, err)
	}
	value, found, err = db.GetAndDelete("handoff-test-key")
	if err != nil || found || value != "" {
		t.Fatalf("second take = %q %v %v", value, found, err)
	}
}

func TestCheckIfCurrentFollowsExtendIfCurrentAndWritesNothing(t *testing.T) {
	db := new(RedisDBHandler)
	if _, err := db.Connect("localhost:6379", "", 0); err != nil {
		t.Error(err)
		return
	}
	const key, counter, blocking = "check-test-key", "check-test-counter", "check-test-blocking"
	clean := func() {
		for _, name := range []string{key, counter, blocking} {
			_ = db.Delete(name)
		}
	}
	clean()
	t.Cleanup(clean)
	requireResult := func(expected int64, want types.KeyResult) {
		t.Helper()
		checked, err := db.CheckIfCurrent(key, counter, blocking, expected)
		requireNoError(t, err)
		if checked != want {
			t.Fatalf("check = %v, want %v", checked, want)
		}
	}
	requireResult(0, types.KeyMissing)
	requireNoError(t, db.Set(key, "value", time.Minute))
	requireResult(0, types.KeyWritten)
	requireResult(1, types.KeyOutdated)
	requireNoError(t, db.Set(counter, "1", time.Minute))
	requireResult(0, types.KeyOutdated)
	requireResult(1, types.KeyWritten)
	if ttl := db.Client.PTTL(key).Val(); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("the check changed the expiry: %v", ttl)
	}
	requireNoError(t, db.Set(blocking, "1", time.Minute))
	requireResult(1, types.KeyBlocked)
	extended, err := db.ExtendIfCurrent(key, counter, blocking, 1, 0)
	requireNoError(t, err)
	if extended != types.KeyBlocked {
		t.Fatalf("extend = %v", extended)
	}
}
