package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"api-rate-limiter/internal/ratelimiter"
)

type fakeLimiter struct {
	result   ratelimiter.Result
	err      error
	lastKey  string
	lastCost int
}

func (f *fakeLimiter) AllowN(_ context.Context, key string, n int) (ratelimiter.Result, error) {
	f.lastKey = key
	f.lastCost = n
	return f.result, f.err
}

func TestRateLimit_Allowed(t *testing.T) {
	lim := &fakeLimiter{
		result: ratelimiter.Result{
			Allowed:   true,
			Remaining: 9,
			Limit:     10,
		},
	}

	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	handler := RateLimit(lim, Options{Cost: 3})(next)

	req := httptest.NewRequest(http.MethodGet, "/api/heavy", nil)
	req.Header.Set("X-User-ID", "alice")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if !called {
		t.Fatal("expected next handler to be called")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	if lim.lastKey != "user:alice" {
		t.Fatalf("expected key user:alice, got %q", lim.lastKey)
	}
	if lim.lastCost != 3 {
		t.Fatalf("expected cost 3, got %d", lim.lastCost)
	}
	if got := rec.Header().Get("X-RateLimit-Limit"); got != "10" {
		t.Fatalf("expected X-RateLimit-Limit=10, got %q", got)
	}
	if got := rec.Header().Get("X-RateLimit-Remaining"); got != "9" {
		t.Fatalf("expected X-RateLimit-Remaining=9, got %q", got)
	}
}

func TestRateLimit_Denied(t *testing.T) {
	lim := &fakeLimiter{
		result: ratelimiter.Result{
			Allowed:    false,
			Remaining:  0,
			RetryAfter: 1200 * time.Millisecond,
			Limit:      5,
		},
	}

	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	handler := RateLimit(lim, Options{})(next)

	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req.Header.Set("X-API-Key", "secret-123")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if called {
		t.Fatal("expected next handler NOT to be called when rate limited")
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected status 429, got %d", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("expected Retry-After=2 (ceil of 1.2s), got %q", got)
	}
	if got := rec.Header().Get("X-RateLimit-Remaining"); got != "0" {
		t.Fatalf("expected X-RateLimit-Remaining=0, got %q", got)
	}

	var body errorResponse
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("failed to decode JSON response: %v", err)
	}
	if body.Error != "rate_limit_exceeded" {
		t.Fatalf("expected error=rate_limit_exceeded, got %q", body.Error)
	}
	if body.RetryAfterMS != 1200 {
		t.Fatalf("expected retry_after_ms=1200, got %d", body.RetryAfterMS)
	}
}

func TestRateLimit_FailOpenAndFailClosed(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	lim := &fakeLimiter{err: errors.New("redis connection refused")}

	t.Run("fail open allows request", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
		RateLimit(lim, Options{FailOpen: true})(next).ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on fail open, got %d", rec.Code)
		}
		if got := rec.Header().Get("X-RateLimit-Status"); got != "degraded" {
			t.Fatalf("expected X-RateLimit-Status=degraded, got %q", got)
		}
	})

	t.Run("fail closed returns 503", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
		RateLimit(lim, Options{FailOpen: false})(next).ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 on fail closed, got %d", rec.Code)
		}
	})
}

func TestDefaultKeyFunc(t *testing.T) {
	tests := []struct {
		name       string
		trustProxy bool
		apiKey     string
		userID     string
		xff        string
		remoteAddr string
		want       string
	}{
		{
			name:       "prefers API key over user ID and IP",
			trustProxy: true,
			apiKey:     "k1",
			userID:     "u1",
			xff:        "203.0.113.1",
			remoteAddr: "10.0.0.1:1234",
			want:       "apikey:k1",
		},
		{
			name:       "prefers user ID over IP",
			userID:     "u1",
			remoteAddr: "10.0.0.1:1234",
			want:       "user:u1",
		},
		{
			name:       "uses X-Forwarded-For when trustProxy is true",
			trustProxy: true,
			xff:        "203.0.113.9, 10.0.0.2",
			remoteAddr: "10.0.0.1:1234",
			want:       "ip:203.0.113.9",
		},
		{
			name:       "ignores X-Forwarded-For when trustProxy is false",
			trustProxy: false,
			xff:        "203.0.113.9",
			remoteAddr: "10.0.0.1:1234",
			want:       "ip:10.0.0.1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.apiKey != "" {
				req.Header.Set("X-API-Key", tc.apiKey)
			}
			if tc.userID != "" {
				req.Header.Set("X-User-ID", tc.userID)
			}
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}

			got := DefaultKeyFunc(tc.trustProxy)(req)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
