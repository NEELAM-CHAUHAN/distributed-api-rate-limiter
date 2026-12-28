package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"api-rate-limiter/internal/config"
	"api-rate-limiter/internal/middleware"
	"api-rate-limiter/internal/ratelimiter"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	cfg, err := config.Load()
	if err != nil {
		logger.Error("failed to load configuration", "error", err)
		os.Exit(1)
	}

	rdb := redis.NewClient(&redis.Options{
		Addr:         cfg.RedisAddr,
		Password:     cfg.RedisPassword,
		DB:           cfg.RedisDB,
		DialTimeout:  1 * time.Second,
		ReadTimeout:  1 * time.Second,
		WriteTimeout: 1 * time.Second, MaxRetries: 1,
	})
	defer func() {
		if err := rdb.Close(); err != nil {
			logger.Error("failed to close redis client", "error", err)
		}
	}()

	// Verify Redis connectivity at startup (log a warning rather than exiting
	// immediately if FailOpen is enabled so the behavior can also be tested).
	pingCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		logger.Warn("redis ping failed at startup", "addr", cfg.RedisAddr, "error", err)
	} else {
		logger.Info("connected to redis", "addr", cfg.RedisAddr)
	}
	cancel()

	limiter, err := ratelimiter.NewTokenBucket(ratelimiter.Config{
		Client:         rdb,
		KeyPrefix:      cfg.KeyPrefix,
		Capacity:       cfg.Capacity,
		RefillRate:     cfg.RefillRate,
		RefillInterval: cfg.RefillInterval,
		UseLocalClock:  false, // Use Redis TIME so multiple instances share one clock.
	})
	if err != nil {
		logger.Error("failed to initialize rate limiter", "error", err)
		os.Exit(1)
	}

	keyFunc := middleware.DefaultKeyFunc(cfg.TrustProxy)
	standardLimit := middleware.RateLimit(limiter, middleware.Options{
		KeyFunc:    keyFunc,
		Cost:       1,
		FailOpen:   cfg.FailOpen,
		TrustProxy: cfg.TrustProxy,
		Logger:     logger,
	})
	heavyLimit := middleware.RateLimit(limiter, middleware.Options{
		KeyFunc:    keyFunc,
		Cost:       3, // Demonstrates weighted endpoints consuming multiple tokens atomically.
		FailOpen:   cfg.FailOpen,
		TrustProxy: cfg.TrustProxy,
		Logger:     logger,
	})

	mux := http.NewServeMux()

	// Unprotected health check endpoint.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 1*time.Second)
		defer cancel()

		redisStatus := "ok"
		statusCode := http.StatusOK
		if err := rdb.Ping(ctx).Err(); err != nil {
			redisStatus = "unreachable"
			statusCode = http.StatusServiceUnavailable
		}

		writeJSON(w, statusCode, map[string]any{
			"status":      redisStatus,
			"instance_id": cfg.InstanceID,
			"redis_addr":  cfg.RedisAddr,
		})
	})

	// Standard rate-limited endpoint (cost: 1 token).
	mux.Handle("GET /api/data", standardLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"message":     "request allowed",
			"instance_id": cfg.InstanceID,
			"client_key":  keyFunc(r),
			"cost":        1,
			"remaining":   w.Header().Get("X-RateLimit-Remaining"),
			"limit":       w.Header().Get("X-RateLimit-Limit"),
			"timestamp":   time.Now().UTC().Format(time.RFC3339Nano),
		})
	})))

	// Weighted endpoint (cost: 3 tokens) demonstrating atomic multi-token consumption.
	mux.Handle("GET /api/heavy", heavyLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"message":     "heavy request allowed",
			"instance_id": cfg.InstanceID,
			"client_key":  keyFunc(r),
			"cost":        3,
			"remaining":   w.Header().Get("X-RateLimit-Remaining"),
			"limit":       w.Header().Get("X-RateLimit-Limit"),
			"timestamp":   time.Now().UTC().Format(time.RFC3339Nano),
		})
	})))

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Listen for SIGINT / SIGTERM for graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		logger.Info("starting server",
			"instance_id", cfg.InstanceID,
			"port", cfg.Port,
			"capacity", cfg.Capacity,
			"refill_rate", cfg.RefillRate,
			"refill_interval", cfg.RefillInterval.String(),
			"fail_open", cfg.FailOpen,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down server", "instance_id", cfg.InstanceID)

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
