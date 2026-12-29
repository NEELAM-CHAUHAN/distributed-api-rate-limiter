package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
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

//go:embed web/*
var dashboardFiles embed.FS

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
		WriteTimeout: 1 * time.Second,
		MaxRetries:   1,
	})
	defer func() {
		if err := rdb.Close(); err != nil {
			logger.Error("failed to close redis client", "error", err)
		}
	}()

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
		UseLocalClock:  false,
	})
	if err != nil {
		logger.Error("failed to initialize rate limiter", "error", err)
		os.Exit(1)
	}

	keyFunc := middleware.DefaultKeyFunc(cfg.TrustProxy)
	standardLimit := middleware.RateLimit(limiter, middleware.Options{
		KeyFunc: keyFunc, Cost: 1, FailOpen: cfg.FailOpen,
		TrustProxy: cfg.TrustProxy, Logger: logger,
	})
	heavyLimit := middleware.RateLimit(limiter, middleware.Options{
		KeyFunc: keyFunc, Cost: 3, FailOpen: cfg.FailOpen,
		TrustProxy: cfg.TrustProxy, Logger: logger,
	})

	mux := http.NewServeMux()

	// Serve the dashboard directly from the Go application.
	webContent, err := fs.Sub(dashboardFiles, "web")
	if err != nil {
		logger.Error("failed to load dashboard files", "error", err)
		os.Exit(1)
	}
	mux.Handle("GET /", http.FileServer(http.FS(webContent)))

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
			"status": redisStatus, "instance_id": cfg.InstanceID, "redis_addr": cfg.RedisAddr,
		})
	})

	mux.Handle("GET /api/data", standardLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"message": "request allowed", "instance_id": cfg.InstanceID,
			"client_key": keyFunc(r), "cost": 1,
			"remaining": w.Header().Get("X-RateLimit-Remaining"),
			"limit":     w.Header().Get("X-RateLimit-Limit"),
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		})
	})))

	mux.Handle("GET /api/heavy", heavyLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"message": "heavy request allowed", "instance_id": cfg.InstanceID,
			"client_key": keyFunc(r), "cost": 3,
			"remaining": w.Header().Get("X-RateLimit-Remaining"),
			"limit":     w.Header().Get("X-RateLimit-Limit"),
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		})
	})))

	srv := &http.Server{
		Addr: ":" + cfg.Port, Handler: withLocalCORS(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second, WriteTimeout: 10 * time.Second,
		IdleTimeout: 60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		logger.Info("starting server",
			"instance_id", cfg.InstanceID, "port", cfg.Port,
			"capacity", cfg.Capacity, "refill_rate", cfg.RefillRate,
			"refill_interval", cfg.RefillInterval.String(), "fail_open", cfg.FailOpen,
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

// withLocalCORS lets the dashboard hosted by one local instance call the other
// local instance from the browser. It deliberately allows only the local
// development origins used by Docker Compose.
func withLocalCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		switch origin {
		case "http://localhost:8081", "http://localhost:8082",
			"http://127.0.0.1:8081", "http://127.0.0.1:8082":
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "X-API-Key, X-User-ID, Content-Type")
			w.Header().Set("Access-Control-Expose-Headers", "X-RateLimit-Limit, X-RateLimit-Remaining, X-RateLimit-Status, Retry-After")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
