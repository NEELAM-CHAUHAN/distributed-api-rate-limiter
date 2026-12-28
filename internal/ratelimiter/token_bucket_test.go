package ratelimiter

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestNewTokenBucket_Validation(t *testing.T) {
	dummyClient := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
	defer func() { _ = dummyClient.Close() }()

	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{name: "nil client", cfg: Config{}, wantErr: true},
		{name: "negative capacity", cfg: Config{Client: dummyClient, Capacity: -1}, wantErr: true},
		{name: "negative refill rate", cfg: Config{Client: dummyClient, RefillRate: -2}, wantErr: true},
		{name: "negative interval", cfg: Config{Client: dummyClient, RefillInterval: -time.Second}, wantErr: true},
		{name: "valid defaults", cfg: Config{Client: dummyClient}, wantErr: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewTokenBucket(tc.cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("NewTokenBucket() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func newTestRedisClient(t *testing.T) *redis.Client {
	t.Helper()

	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}

	rdb := redis.NewClient(&redis.Options{Addr: addr})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		t.Skipf("skipping Redis integration test (Redis unreachable at %s): %v", addr, err)
	}

	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func uniquePrefix(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("test-ratelimit-%s-%d", t.Name(), time.Now().UnixNano())
}

func TestTokenBucket_RefillWithFakeClock(t *testing.T) {
	rdb := newTestRedisClient(t)
	ctx := context.Background()

	now := time.Unix(1_700_000_000, 0)
	limiter, err := NewTokenBucket(Config{
		Client:         rdb,
		KeyPrefix:      uniquePrefix(t),
		Capacity:       3,
		RefillRate:     1,
		RefillInterval: time.Second,
		UseLocalClock:  true,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewTokenBucket failed: %v", err)
	}

	key := "user-refill"
	t.Cleanup(func() { _ = rdb.Del(context.Background(), limiter.keyPrefix+":"+key).Err() })

	// Consume all 3 tokens.
	for i := 0; i < 3; i++ {
		res, err := limiter.Allow(ctx, key)
		if err != nil {
			t.Fatalf("Allow #%d error: %v", i+1, err)
		}
		if !res.Allowed {
			t.Fatalf("Allow #%d expected allowed", i+1)
		}
		wantRem := float64(2 - i)
		if res.Remaining != wantRem {
			t.Fatalf("Allow #%d remaining = %v, want %v", i+1, res.Remaining, wantRem)
		}
	}

	// 4th request at the same timestamp must be denied with ~1s retry-after.
	denied, err := limiter.Allow(ctx, key)
	if err != nil {
		t.Fatalf("Allow #4 error: %v", err)
	}
	if denied.Allowed {
		t.Fatal("Allow #4 expected denied")
	}
	if denied.RetryAfter != time.Second {
		t.Fatalf("Allow #4 RetryAfter = %v, want 1s", denied.RetryAfter)
	}

	// Advance 400ms: still no full interval elapsed.
	now = now.Add(400 * time.Millisecond)
	stillDenied, err := limiter.Allow(ctx, key)
	if err != nil {
		t.Fatalf("Allow after 400ms error: %v", err)
	}
	if stillDenied.Allowed {
		t.Fatal("expected denied after only 400ms")
	}
	if stillDenied.RetryAfter != 600*time.Millisecond {
		t.Fatalf("RetryAfter = %v, want 600ms", stillDenied.RetryAfter)
	}

	// Advance another 600ms (total 1s): 1 token refills and is consumed.
	now = now.Add(600 * time.Millisecond)
	allowed, err := limiter.Allow(ctx, key)
	if err != nil {
		t.Fatalf("Allow after 1s error: %v", err)
	}
	if !allowed.Allowed || allowed.Remaining != 0 {
		t.Fatalf("expected allowed with 0 remaining, got %+v", allowed)
	}
}

func TestTokenBucket_ScriptFlushRecovery(t *testing.T) {
	rdb := newTestRedisClient(t)
	ctx := context.Background()

	limiter, err := NewTokenBucket(Config{
		Client:         rdb,
		KeyPrefix:      uniquePrefix(t),
		Capacity:       5,
		RefillRate:     1,
		RefillInterval: time.Second,
	})
	if err != nil {
		t.Fatalf("NewTokenBucket failed: %v", err)
	}

	key := "user-flush"
	t.Cleanup(func() { _ = rdb.Del(context.Background(), limiter.keyPrefix+":"+key).Err() })

	if res, err := limiter.Allow(ctx, key); err != nil || !res.Allowed {
		t.Fatalf("initial Allow failed: res=%+v err=%v", res, err)
	}

	// Simulate Redis restarting / flushing its Lua script cache.
	if err := rdb.ScriptFlush(ctx).Err(); err != nil {
		t.Fatalf("ScriptFlush failed: %v", err)
	}

	// Limiter must transparently fall back to EVAL and succeed.
	if res, err := limiter.Allow(ctx, key); err != nil || !res.Allowed {
		t.Fatalf("Allow after ScriptFlush failed: res=%+v err=%v", res, err)
	}
}

func TestTokenBucket_ConcurrentAtomicity(t *testing.T) {
	rdb := newTestRedisClient(t)
	ctx := context.Background()

	const (
		capacity   = 10
		goroutines = 50
	)

	limiter, err := NewTokenBucket(Config{
		Client:         rdb,
		KeyPrefix:      uniquePrefix(t),
		Capacity:       capacity,
		RefillRate:     1,
		RefillInterval: time.Minute, // No refills during the burst.
	})
	if err != nil {
		t.Fatalf("NewTokenBucket failed: %v", err)
	}

	key := "shared-user"
	t.Cleanup(func() { _ = rdb.Del(context.Background(), limiter.keyPrefix+":"+key).Err() })

	var (
		wg      sync.WaitGroup
		startCh = make(chan struct{})
		allowed atomic.Int64
		denied  atomic.Int64
	)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			res, err := limiter.Allow(ctx, key)
			if err != nil {
				t.Errorf("concurrent Allow error: %v", err)
				return
			}
			if res.Allowed {
				allowed.Add(1)
			} else {
				denied.Add(1)
			}
		}()
	}

	close(startCh)
	wg.Wait()

	if got := allowed.Load(); got != capacity {
		t.Fatalf("expected exactly %d allowed requests, got %d", capacity, got)
	}
	if got := denied.Load(); got != goroutines-capacity {
		t.Fatalf("expected exactly %d denied requests, got %d", goroutines-capacity, got)
	}
}
