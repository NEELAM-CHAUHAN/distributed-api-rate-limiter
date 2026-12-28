// Package middleware provides HTTP middleware that enforces token bucket rate limits.
package middleware

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"api-rate-limiter/internal/ratelimiter"
)

// Limiter is the minimal contract the middleware needs from a rate limiter.
// Defining it here keeps HTTP tests decoupled from Redis.
type Limiter interface {
	AllowN(ctx context.Context, key string, n int) (ratelimiter.Result, error)
}

// KeyFunc extracts a quota identifier (e.g. API key, user ID, or client IP) from a request.
type KeyFunc func(r *http.Request) string

// Options configures the HTTP rate limit middleware.
type Options struct {
	// KeyFunc identifies who is making the request. Defaults to DefaultKeyFunc(TrustProxy).
	KeyFunc KeyFunc

	// Cost is the number of tokens consumed per request. Defaults to 1.
	Cost int

	// FailOpen determines behavior when Redis is unavailable.
	// true  -> allow request and set X-RateLimit-Status: degraded
	// false -> reject request with 503 Service Unavailable
	FailOpen bool

	// TrustProxy enables reading the left-most IP from X-Forwarded-For.
	// Only enable when running behind a trusted reverse proxy or load balancer.
	TrustProxy bool

	// Logger records rate limiter errors. Defaults to slog.Default().
	Logger *slog.Logger
}

type errorResponse struct {
	Error        string `json:"error"`
	Message      string `json:"message"`
	RetryAfterMS int64  `json:"retry_after_ms,omitempty"`
}

// RateLimit returns HTTP middleware that checks the rate limiter before calling next.
func RateLimit(limiter Limiter, opts Options) func(http.Handler) http.Handler {
	keyFunc := opts.KeyFunc
	if keyFunc == nil {
		keyFunc = DefaultKeyFunc(opts.TrustProxy)
	}

	cost := opts.Cost
	if cost <= 0 {
		cost = 1
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := keyFunc(r)

			backendCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()

			res, err := limiter.AllowN(backendCtx, key, cost)
			if err != nil {
				logger.Error("rate limiter backend error", "key", key, "error", err)
				if opts.FailOpen {
					w.Header().Set("X-RateLimit-Status", "degraded")
					next.ServeHTTP(w, r)
					return
				}
				writeJSON(w, http.StatusServiceUnavailable, errorResponse{
					Error:   "service_unavailable",
					Message: "Rate limiter is temporarily unavailable. Please try again shortly.",
				})
				return
			}

			// Always attach visibility headers so clients can self-throttle.
			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(res.Limit))
			w.Header().Set("X-RateLimit-Remaining", formatRemaining(res.Remaining))

			if !res.Allowed {
				retrySeconds := int(math.Ceil(res.RetryAfter.Seconds()))
				if retrySeconds < 1 {
					retrySeconds = 1
				}
				w.Header().Set("Retry-After", strconv.Itoa(retrySeconds))
				writeJSON(w, http.StatusTooManyRequests, errorResponse{
					Error:        "rate_limit_exceeded",
					Message:      "Too many requests. Please wait before retrying.",
					RetryAfterMS: res.RetryAfter.Milliseconds(),
				})
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// DefaultKeyFunc prefers explicit identity headers (X-API-Key, X-User-ID)
// and falls back to the client IP address.
func DefaultKeyFunc(trustProxy bool) KeyFunc {
	return func(r *http.Request) string {
		if apiKey := strings.TrimSpace(r.Header.Get("X-API-Key")); apiKey != "" {
			return "apikey:" + apiKey
		}
		if userID := strings.TrimSpace(r.Header.Get("X-User-ID")); userID != "" {
			return "user:" + userID
		}
		return "ip:" + ClientIP(r, trustProxy)
	}
}

// ClientIP extracts the caller IP address, honoring X-Forwarded-For only when trustProxy is true.
func ClientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if ip := strings.TrimSpace(parts[0]); ip != "" {
				return ip
			}
		}
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

func formatRemaining(remaining float64) string {
	if remaining < 0 {
		remaining = 0
	}
	// Show integer when exact (e.g. "9"), otherwise trim trailing zeroes (e.g. "9.5").
	return strconv.FormatFloat(remaining, 'f', -1, 64)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// RetryAfterDuration is a small helper for tests/debugging to parse Retry-After seconds.
func RetryAfterDuration(header string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}
