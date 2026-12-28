// Package config loads application configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

// Config holds runtime settings for the rate-limited HTTP server.
type Config struct {
	Port           string
	InstanceID     string
	RedisAddr      string
	RedisPassword  string
	RedisDB        int
	Capacity       int
	RefillRate     float64
	RefillInterval time.Duration
	KeyPrefix      string
	FailOpen       bool
	TrustProxy     bool
}

// Load reads configuration from environment variables with sensible local defaults.
func Load() (Config, error) {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "server-1"
	}

	redisDB, err := getEnvInt("REDIS_DB", 0)
	if err != nil {
		return Config{}, err
	}

	capacity, err := getEnvInt("RATE_LIMIT_CAPACITY", 10)
	if err != nil {
		return Config{}, err
	}

	refillRate, err := getEnvFloat("RATE_LIMIT_REFILL_RATE", 1.0)
	if err != nil {
		return Config{}, err
	}

	refillInterval, err := getEnvDuration("RATE_LIMIT_REFILL_INTERVAL", time.Second)
	if err != nil {
		return Config{}, err
	}

	failOpen, err := getEnvBool("FAIL_OPEN", true)
	if err != nil {
		return Config{}, err
	}

	trustProxy, err := getEnvBool("TRUST_PROXY", false)
	if err != nil {
		return Config{}, err
	}

	return Config{
		Port:           getEnvString("PORT", "8080"),
		InstanceID:     getEnvString("INSTANCE_ID", hostname),
		RedisAddr:      getEnvString("REDIS_ADDR", "localhost:6379"),
		RedisPassword:  getEnvString("REDIS_PASSWORD", ""),
		RedisDB:        redisDB,
		Capacity:       capacity,
		RefillRate:     refillRate,
		RefillInterval: refillInterval,
		KeyPrefix:      getEnvString("RATE_LIMIT_KEY_PREFIX", "ratelimit"),
		FailOpen:       failOpen,
		TrustProxy:     trustProxy,
	}, nil
}

func getEnvString(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid integer for %s: %w", key, err)
	}
	return n, nil
}

func getEnvFloat(key string, fallback float64) (float64, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid float for %s: %w", key, err)
	}
	return f, nil
}

func getEnvDuration(key string, fallback time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid duration for %s: %w", key, err)
	}
	return d, nil
}

func getEnvBool(key string, fallback bool) (bool, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("invalid bool for %s: %w", key, err)
	}
	return b, nil
}
