// Package ratelimiter provides a distributed Redis-backed token bucket rate limiter.
//
// Each request runs a Lua script atomically inside Redis so multiple API servers
// can safely share user quotas without race conditions.
package ratelimiter

import (
	"context"
	"crypto/sha1"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

//go:embed token_bucket.lua
var tokenBucketScript string

// Default configuration values matching the Redis documentation reference.
const (
	DefaultCapacity       = 10
	DefaultRefillRate     = 1.0
	DefaultRefillInterval = time.Second
	DefaultKeyPrefix      = "ratelimit"
)

// Result contains the outcome of a rate limit check.
type Result struct {
	Allowed    bool
	Remaining  float64
	RetryAfter time.Duration
	Limit      int
}

// Config configures a TokenBucket rate limiter.
type Config struct {
	// Client is the Redis client used to execute Lua scripts. Required.
	Client *redis.Client

	// KeyPrefix is prepended to every bucket key (e.g. "ratelimit:<key>").
	// Defaults to "ratelimit".
	KeyPrefix string

	// Capacity is the maximum burst size (tokens) stored in a bucket.
	// Defaults to 10.
	Capacity int

	// RefillRate is the number of tokens added each RefillInterval.
	// Defaults to 1.0.
	RefillRate float64

	// RefillInterval is how often RefillRate tokens are added.
	// Defaults to 1s.
	RefillInterval time.Duration

	// UseLocalClock sends this server's local clock instead of reading Redis's
	// authoritative TIME command. Leave false (the default) in production so
	// multiple API servers share one clock without skew. Set true only when
	// injecting a deterministic Now function in tests.
	UseLocalClock bool

	// Now returns the current time when UseLocalClock is true.
	// Defaults to time.Now.
	Now func() time.Time
}

// TokenBucket is a thread-safe, Redis-backed token bucket rate limiter.
//
// It caches the Lua script's SHA-1 digest and invokes EVALSHA on the hot path,
// falling back to EVAL automatically if Redis flushes or restarts its script cache.
type TokenBucket struct {
	client         *redis.Client
	keyPrefix      string
	capacity       int
	refillRate     float64
	refillInterval float64 // seconds
	useLocalClock  bool
	nowFunc        func() time.Time

	mu           sync.RWMutex
	scriptSHA    string
	scriptLoaded bool
}

// NewTokenBucket validates cfg, applies sensible defaults, and returns a new TokenBucket.
func NewTokenBucket(cfg Config) (*TokenBucket, error) {
	if cfg.Client == nil {
		return nil, errors.New("ratelimiter: redis client is required")
	}

	capacity := cfg.Capacity
	if capacity == 0 {
		capacity = DefaultCapacity
	}
	if capacity < 0 {
		return nil, fmt.Errorf("ratelimiter: capacity must be > 0, got %d", capacity)
	}

	refillRate := cfg.RefillRate
	if refillRate == 0 {
		refillRate = DefaultRefillRate
	}
	if refillRate < 0 {
		return nil, fmt.Errorf("ratelimiter: refill rate must be > 0, got %v", refillRate)
	}

	refillInterval := cfg.RefillInterval
	if refillInterval == 0 {
		refillInterval = DefaultRefillInterval
	}
	if refillInterval < 0 {
		return nil, fmt.Errorf("ratelimiter: refill interval must be > 0, got %v", refillInterval)
	}

	keyPrefix := strings.TrimSpace(cfg.KeyPrefix)
	if keyPrefix == "" {
		keyPrefix = DefaultKeyPrefix
	}

	nowFunc := cfg.Now
	if nowFunc == nil {
		nowFunc = time.Now
	}

	sum := sha1.Sum([]byte(tokenBucketScript))

	return &TokenBucket{
		client:         cfg.Client,
		keyPrefix:      keyPrefix,
		capacity:       capacity,
		refillRate:     refillRate,
		refillInterval: refillInterval.Seconds(),
		useLocalClock:  cfg.UseLocalClock,
		nowFunc:        nowFunc,
		scriptSHA:      fmt.Sprintf("%x", sum),
	}, nil
}

// Allow attempts to consume 1 token from the bucket identified by key.
func (tb *TokenBucket) Allow(ctx context.Context, key string) (Result, error) {
	return tb.AllowN(ctx, key, 1)
}

// AllowN attempts to consume n tokens atomically from the bucket identified by key.
func (tb *TokenBucket) AllowN(ctx context.Context, key string, n int) (Result, error) {
	if strings.TrimSpace(key) == "" {
		return Result{}, errors.New("ratelimiter: key must not be empty")
	}
	if n <= 0 {
		return Result{}, fmt.Errorf("ratelimiter: requested tokens must be > 0, got %d", n)
	}

	redisKey := tb.keyPrefix + ":" + key

	// Passing 0 tells token_bucket.lua to read Redis's own TIME command.
	var now float64
	if tb.useLocalClock {
		now = float64(tb.nowFunc().UnixMicro()) / 1e6
	}

	args := []any{
		tb.capacity,
		tb.refillRate,
		tb.refillInterval,
		now,
		n,
	}

	sha := tb.ensureScriptLoaded(ctx)
	raw, err := tb.client.EvalSha(ctx, sha, []string{redisKey}, args...).Result()
	if err != nil {
		if isNoScriptError(err) {
			// Script cache was flushed or Redis restarted: run EVAL to execute and re-cache.
			raw, err = tb.client.Eval(ctx, tokenBucketScript, []string{redisKey}, args...).Result()
			if err != nil {
				return Result{}, fmt.Errorf("ratelimiter: eval fallback failed: %w", err)
			}
			tb.markScriptReloadNeeded()
		} else {
			return Result{}, fmt.Errorf("ratelimiter: evalsha failed: %w", err)
		}
	}

	return tb.parseResult(raw)
}

// Capacity returns the configured maximum bucket capacity.
func (tb *TokenBucket) Capacity() int {
	return tb.capacity
}

// ensureScriptLoaded loads the script into Redis if not yet confirmed loaded.
// Safe for concurrent calls across goroutines.
func (tb *TokenBucket) ensureScriptLoaded(ctx context.Context) string {
	tb.mu.RLock()
	if tb.scriptLoaded {
		sha := tb.scriptSHA
		tb.mu.RUnlock()
		return sha
	}
	fallbackSHA := tb.scriptSHA
	tb.mu.RUnlock()

	tb.mu.Lock()
	defer tb.mu.Unlock()

	// Double-check after acquiring write lock.
	if tb.scriptLoaded {
		return tb.scriptSHA
	}

	sha, err := tb.client.ScriptLoad(ctx, tokenBucketScript).Result()
	if err != nil {
		// Return precomputed SHA so the caller still attempts EVALSHA or surfaces the real error.
		return fallbackSHA
	}

	tb.scriptSHA = sha
	tb.scriptLoaded = true
	return sha
}

func (tb *TokenBucket) markScriptReloadNeeded() {
	tb.mu.Lock()
	tb.scriptLoaded = false
	tb.mu.Unlock()
}

func (tb *TokenBucket) parseResult(raw any) (Result, error) {
	slice, ok := raw.([]any)
	if !ok || len(slice) < 3 {
		return Result{}, fmt.Errorf("ratelimiter: unexpected redis response: %T (%v)", raw, raw)
	}

	allowedVal, ok := slice[0].(int64)
	if !ok {
		return Result{}, fmt.Errorf("ratelimiter: unexpected allowed field type: %T", slice[0])
	}

	remaining, err := toFloat64(slice[1])
	if err != nil {
		return Result{}, fmt.Errorf("ratelimiter: invalid remaining tokens value: %w", err)
	}

	retryAfterMS, err := toInt64(slice[2])
	if err != nil {
		return Result{}, fmt.Errorf("ratelimiter: invalid retry_after_ms value: %w", err)
	}

	return Result{
		Allowed:    allowedVal == 1,
		Remaining:  remaining,
		RetryAfter: time.Duration(retryAfterMS) * time.Millisecond,
		Limit:      tb.capacity,
	}, nil
}

func isNoScriptError(err error) bool {
	return err != nil && strings.Contains(strings.ToUpper(err.Error()), "NOSCRIPT")
}

func toFloat64(v any) (float64, error) {
	switch val := v.(type) {
	case string:
		return strconv.ParseFloat(val, 64)
	case float64:
		return val, nil
	case int64:
		return float64(val), nil
	default:
		return 0, fmt.Errorf("unsupported type %T", v)
	}
}

func toInt64(v any) (int64, error) {
	switch val := v.(type) {
	case int64:
		return val, nil
	case string:
		return strconv.ParseInt(val, 10, 64)
	case float64:
		return int64(val), nil
	default:
		return 0, fmt.Errorf("unsupported type %T", v)
	}
}
