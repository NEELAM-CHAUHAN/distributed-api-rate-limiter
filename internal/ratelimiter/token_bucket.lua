-- Atomic Token Bucket rate limiter for Redis.
--
-- Based on the canonical algorithm in redis/docs:
--   content/develop/use-cases/rate-limiter/go/token_bucket.go
--
-- Enhancements over the baseline:
--   1. Uses Redis server TIME by default so multiple app servers share one clock.
--   2. Uses HSET (replacing deprecated HMSET) and sets EXPIRE so idle keys clean up.
--   3. Returns retry_after_ms so callers can emit an accurate Retry-After header.
--   4. Supports consuming N tokens per request (defaults to 1).
--   5. Encodes remaining tokens as a string so RESP2 does not truncate floats.

if redis.replicate_commands then
    redis.replicate_commands()
end

local key             = KEYS[1]
local capacity        = tonumber(ARGV[1])
local refill_rate     = tonumber(ARGV[2])
local refill_interval = tonumber(ARGV[3])
local now             = tonumber(ARGV[4])
local requested       = tonumber(ARGV[5]) or 1

if not capacity or capacity <= 0 then
    return redis.error_reply('ERR capacity must be > 0')
end
if not refill_rate or refill_rate <= 0 then
    return redis.error_reply('ERR refill_rate must be > 0')
end
if not refill_interval or refill_interval <= 0 then
    return redis.error_reply('ERR refill_interval must be > 0')
end
if requested <= 0 then
    return redis.error_reply('ERR requested tokens must be > 0')
end

-- If caller passed now <= 0 (or omitted it), use Redis's authoritative clock.
if not now or now <= 0 then
    local t = redis.call('TIME')
    now = tonumber(t[1]) + (tonumber(t[2]) / 1000000)
end

-- Read existing bucket state or initialize a full bucket on first request.
local bucket = redis.call('HMGET', key, 'tokens', 'last_refill')
local tokens = tonumber(bucket[1])
local last_refill = tonumber(bucket[2])

if tokens == nil or last_refill == nil then
    tokens = capacity
    last_refill = now
end

-- Guard against clock skew moving backwards (relevant if using caller timestamps).
local time_passed = now - last_refill
if time_passed < 0 then
    time_passed = 0
end

-- Discrete interval refill: add refill_rate tokens for each full interval elapsed.
local refills = math.floor(time_passed / refill_interval)
if refills > 0 then
    tokens = math.min(capacity, tokens + (refills * refill_rate))
    last_refill = last_refill + (refills * refill_interval)
end

-- Reset last_refill when full so idle duration does not accumulate stale time.
if tokens >= capacity then
    last_refill = now
end

-- Attempt to consume the requested tokens atomically.
local allowed = 0
local retry_after_ms = 0

if tokens >= requested then
    tokens = tokens - requested
    allowed = 1
else
    local deficit = requested - tokens
    local intervals_needed = math.ceil(deficit / refill_rate)
    local next_refill_at = last_refill + (intervals_needed * refill_interval)
    retry_after_ms = math.ceil(math.max(0, next_refill_at - now) * 1000)
end

-- Expire idle buckets after 2x the time it takes to refill from empty to full.
local full_refill_seconds = math.ceil(capacity / refill_rate) * refill_interval
local ttl_seconds = math.max(1, math.ceil(full_refill_seconds * 2))

redis.call(
    'HSET', key,
    'tokens', tostring(tokens),
    'last_refill', string.format('%.6f', last_refill)
)
redis.call('EXPIRE', key, ttl_seconds)

return { allowed, tostring(tokens), retry_after_ms }
