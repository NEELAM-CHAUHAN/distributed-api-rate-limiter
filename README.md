# Distributed API Rate Limiter (Go + Redis + Lua)

A distributed **Token Bucket** rate limiter built with Go, `go-redis/v9`, and an atomic Redis Lua script. Multiple API server instances share a single user quota safely with zero race conditions.

Based on the canonical Redis documentation reference:
[`redis/docs/.../rate-limiter/go/token_bucket.go`](https://github.com/redis/docs/blob/main/content/develop/use-cases/rate-limiter/go/token_bucket.go)

---

## How It Works

```text
  Client ──► api-1 (:8081) ─┐
                             ├──► Redis (Lua Script: atomic refill + spend)
  Client ──► api-2 (:8082) ─┘         Hash: ratelimit:<key>
                                        • tokens
                                        • last_refill
```

Every request executes [`internal/ratelimiter/token_bucket.lua`](internal/ratelimiter/token_bucket.lua) inside Redis as a **single atomic operation**:
1. Read `tokens` and `last_refill` from the user's Redis Hash (`HMGET`). Initialize to full `capacity` on the first request.
2. Calculate how many full `refill_interval` windows have elapsed and refill `tokens` up to `capacity`.
3. If `tokens >= requested`, decrement and return `{1, remaining, 0}`.
4. Otherwise return `{0, remaining, retry_after_ms}`.
5. Persist the updated hash with `HSET` and set an automatic `EXPIRE` TTL so inactive keys don't leak memory.

Because Redis executes Lua scripts single-threadedly, no two API servers can read stale token counts and double-spend a user's quota.

---

## Project Layout

```text
.
├── cmd/server/main.go                 # HTTP server (/health, /api/data, /api/heavy)
├── internal/
│   ├── config/config.go               # Environment variable configuration
│   ├── ratelimiter/
│   │   ├── token_bucket.lua           # Atomic Lua token bucket script (embedded into binary)
│   │   ├── token_bucket.go            # Go wrapper (EVALSHA + NOSCRIPT fallback, mutex-safe)
│   │   └── token_bucket_test.go       # Validation, fake-clock refill, flush recovery & concurrency tests
│   └── middleware/
│       ├── ratelimit.go               # HTTP middleware (429, headers, fail-open/closed)
│       └── ratelimit_test.go          # Unit tests (no Redis required)
├── Dockerfile                         # Multi-stage container build
├── docker-compose.yml                 # Redis + 2 API servers sharing quotas
└── go.mod
```

---

## What Was Improved Over the Reference `token_bucket.go`

| Area | Reference (`redis/docs`) | This Project |
|---|---|---|
| Clock source | Local server `time.Now()` | Redis `TIME` by default (avoids clock skew across servers); injectable clock for tests |
| Memory cleanup | Keys live forever | `EXPIRE` set to `2x` full refill time |
| Deprecated command | `HMSET` | `HSET` |
| Retry guidance | Returns `{allowed, tokens}` | Also returns `retry_after_ms` for HTTP `Retry-After` |
| Float precision | Raw Lua float return (RESP2 truncates) | Encodes remaining tokens as string and `last_refill` with `%.6f` |
| Concurrency safety | Unlocked `scriptLoaded` / `scriptSHA` | Protected with `sync.RWMutex` |
| Fallback handling | Falls back to `EVAL` on any error | Falls back to `EVAL` only on `NOSCRIPT` errors |
| Weighted requests | Always consumes 1 token | Supports `AllowN` (e.g., `/api/heavy` costs 3 tokens) |

---

## Running With Docker Compose (2 Servers Sharing a Quota)

This is the easiest way to see multiple servers sharing a single quota:

```bash
docker compose up --build
```

Then send alternating requests to `api-1` (`:8081`) and `api-2` (`:8082`) using the same `X-User-ID`:

```bash
curl -i -H "X-User-ID: alice" http://localhost:8081/api/data
curl -i -H "X-User-ID: alice" http://localhost:8082/api/data
```

Both servers decrement the **exact same** bucket (capacity `5`, refills `1` token every `2s`). On the 6th rapid request, you'll receive HTTP `429 Too Many Requests` with `Retry-After` and `X-RateLimit-Remaining: 0`.

Try the weighted endpoint (costs `3` tokens):

```bash
curl -i -H "X-User-ID: bob" http://localhost:8081/api/heavy
```

---

## Running Locally (Without Docker)

1. Install **Go 1.26+** (`github.com/redis/go-redis/v9` v9.24+ requires Go 1.26) and start **Redis** on `localhost:6379`.
2. Download dependencies and generate `go.sum`:
   ```bash
   go mod tidy
   ```
3. Run the server:
   ```bash
   go run ./cmd/server
   ```
4. Run tests (including the race detector):
   ```bash
   go test -race -v ./...
   ```
   > Middleware and config-validation tests run without Redis. Integration and concurrency tests automatically run when Redis is reachable at `REDIS_ADDR` (default `localhost:6379`).

---

## Environment Variables

| Variable | Default | Description |
|---|---|---|
| `PORT` | `8080` | HTTP port to listen on |
| `INSTANCE_ID` | hostname | Returned in responses to identify which server handled the request |
| `REDIS_ADDR` | `localhost:6379` | Redis `host:port` |
| `REDIS_PASSWORD` | `""` | Redis password (optional) |
| `REDIS_DB` | `0` | Redis DB index |
| `RATE_LIMIT_CAPACITY` | `10` | Maximum tokens (burst size) |
| `RATE_LIMIT_REFILL_RATE` | `1` | Tokens added per interval |
| `RATE_LIMIT_REFILL_INTERVAL` | `1s` | Duration between refills |
| `RATE_LIMIT_KEY_PREFIX` | `ratelimit` | Redis key prefix |
| `FAIL_OPEN` | `true` | `true` allows traffic if Redis is down; `false` returns `503` |
| `TRUST_PROXY` | `false` | Trust `X-Forwarded-For` header for client IP |
