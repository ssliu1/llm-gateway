// Package ratelimit implements distributed rate limiting: Redis + Lua token buckets (RPM / TPM).
package ratelimit

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// takeScript checks and deducts two token buckets (request-count bucket + token bucket) in one step: either both are charged or neither is.
//
// Why Lua: a token bucket is "read tokens -> refill by elapsed time -> decide -> deduct -> write back".
// If that is done with several Go commands, concurrent gateway instances read the same stale value and all let the request through (over-admission).
// Redis runs a Lua script atomically, nothing can interleave with it, so multiple instances cannot over-admit.
//
// Why Redis TIME: local clocks drift between instances, so refilling the same bucket with different clocks would be inaccurate.
//
// KEYS[1]=request bucket KEYS[2]=token bucket
// ARGV: reqCap reqRate(refill per second) tokCap tokRate tokCost
// reqCap/tokCap of 0 means that dimension is unlimited. The request bucket is always charged 1.
// Returns {allowed(1/0), denied dimension(0 none, 1 rpm, 2 tpm), wait ms, request bucket left, token bucket left}
const takeScript = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local function refill(key, cap, rate)
  local d = redis.call('HMGET', key, 'tokens', 'ts')
  local tokens = tonumber(d[1])
  local ts = tonumber(d[2])
  if tokens == nil then
    tokens = cap
    ts = now
  else
    local elapsed = math.max(0, now - ts)
    tokens = math.min(cap, tokens + elapsed * rate / 1000)
    ts = now
  end
  return tokens, ts
end

local reqCap = tonumber(ARGV[1])
local reqRate = tonumber(ARGV[2])
local tokCap = tonumber(ARGV[3])
local tokRate = tonumber(ARGV[4])
local tokCost = tonumber(ARGV[5])

local reqTokens, reqTs, tokTokens, tokTs
if reqCap > 0 then reqTokens, reqTs = refill(KEYS[1], reqCap, reqRate) end
if tokCap > 0 then tokTokens, tokTs = refill(KEYS[2], tokCap, tokRate) end

local wait = 0
local denied = 0
if reqCap > 0 and reqTokens < 1 then
  denied = 1
  wait = math.ceil((1 - reqTokens) * 1000 / reqRate)
end
if tokCap > 0 then
  -- if one request's estimate exceeds the bucket capacity, only require a full bucket, otherwise it could never get in
  local need = math.min(tokCost, tokCap)
  if tokTokens < need then
    local w = math.ceil((need - tokTokens) * 1000 / tokRate)
    if denied == 0 or w > wait then wait = w end
    if denied == 0 then denied = 2 end
  end
end

if denied == 0 then
  if reqCap > 0 then
    reqTokens = reqTokens - 1
  end
  if tokCap > 0 then
    tokTokens = tokTokens - math.min(tokCost, tokCap)
  end
end

-- always write back the refilled state, allowed or not; TTL is twice the time to refill completely, so idle buckets expire on their own
if reqCap > 0 then
  redis.call('HSET', KEYS[1], 'tokens', tostring(reqTokens), 'ts', reqTs)
  redis.call('PEXPIRE', KEYS[1], math.ceil(reqCap * 1000 / reqRate) * 2 + 1000)
end
if tokCap > 0 then
  redis.call('HSET', KEYS[2], 'tokens', tostring(tokTokens), 'ts', tokTs)
  redis.call('PEXPIRE', KEYS[2], math.ceil(tokCap * 1000 / tokRate) * 2 + 1000)
end

local allowed = 0
if denied == 0 then allowed = 1 end
return {allowed, denied, wait, math.floor(reqTokens or 0), math.floor(tokTokens or 0)}
`

// refundScript returns over-reserved tokens to the bucket (not above capacity).
// KEYS[1]=token bucket ARGV: cap amount
const refundScript = `
local d = redis.call('HGET', KEYS[1], 'tokens')
if not d then return 0 end
local cap = tonumber(ARGV[1])
local tokens = math.min(cap, tonumber(d) + tonumber(ARGV[2]))
redis.call('HSET', KEYS[1], 'tokens', tostring(tokens))
return 1
`

// Limit is one key's rate-limit configuration; 0 means that dimension is unlimited.
type Limit struct {
	RPM int
	TPM int
}

// Result is the outcome of one check.
type Result struct {
	Allowed    bool
	Reason     string        // "rpm" or "tpm" when denied
	RetryAfter time.Duration // suggested wait before retrying when denied
	RPMLeft    int
	TPMLeft    int
	Degraded   bool // true means Redis was unavailable and the local fallback limiter was used
}

// Limiter is the distributed rate limiter. When Redis is unavailable it fails open (lets requests through) and falls back to a local token bucket,
// so a single instance still has basic protection instead of no limiting at all.
type Limiter struct {
	client redis.Scripter
	take   *redis.Script
	refund *redis.Script
	local  *localLimiter
}

// New creates a limiter. go-redis Script tries EVALSHA first and falls back to EVAL when the script is not cached on the server.
func New(client redis.Scripter) *Limiter {
	return &Limiter{
		client: client,
		take:   redis.NewScript(takeScript),
		refund: redis.NewScript(refundScript),
		local:  newLocalLimiter(),
	}
}

func bucketKeys(keyID int64) (string, string) { return namedKeys(strconv.FormatInt(keyID, 10)) }

func namedKeys(name string) (string, string) {
	// The braces are a Redis Cluster hash tag: they keep both buckets of one key on the same shard so the Lua script can touch both.
	return fmt.Sprintf("rl:{%s}:rpm", name), fmt.Sprintf("rl:{%s}:tpm", name)
}

func rate(perMinute int) float64 { return float64(perMinute) / 60.0 }

// Allow checks and pre-deducts: the request count is charged 1, tokens are charged estTokens (estimated input + max_tokens).
func (l *Limiter) Allow(ctx context.Context, keyID int64, lim Limit, estTokens int) Result {
	rk, tk := bucketKeys(keyID)
	return l.allow(ctx, rk, tk, lim, estTokens)
}

// AllowNamed is Allow for buckets that do not belong to an API key, named by the caller (for example
// "login:ip:<address>"). Names must not collide with the decimal ids of API keys, so give them a prefix.
func (l *Limiter) AllowNamed(ctx context.Context, name string, lim Limit, cost int) Result {
	rk, tk := namedKeys(name)
	return l.allow(ctx, rk, tk, lim, cost)
}

// SettleNamed is Settle for a bucket of AllowNamed.
func (l *Limiter) SettleNamed(ctx context.Context, name string, lim Limit, reserved, actual int) {
	_, tk := namedKeys(name)
	l.settle(ctx, tk, lim, reserved, actual)
}

func (l *Limiter) allow(ctx context.Context, rk, tk string, lim Limit, estTokens int) Result {
	if lim.RPM <= 0 && lim.TPM <= 0 {
		return Result{Allowed: true}
	}
	// A negative cost would add tokens to the bucket, so a caller could refill it at will. It costs nothing instead.
	estTokens = max(estTokens, 0)
	res, err := l.take.Run(ctx, l.client, []string{rk, tk},
		lim.RPM, strconv.FormatFloat(rate(lim.RPM), 'f', 6, 64),
		lim.TPM, strconv.FormatFloat(rate(lim.TPM), 'f', 6, 64),
		estTokens).Int64Slice()
	if err != nil {
		// fail-open: do not fail every request when Redis has problems; use the local limiter as a fallback
		r := l.local.allow(rk, tk, lim, estTokens)
		r.Degraded = true
		return r
	}
	out := Result{
		Allowed:    res[0] == 1,
		RetryAfter: time.Duration(res[2]) * time.Millisecond,
		RPMLeft:    int(res[3]),
		TPMLeft:    int(res[4]),
	}
	switch res[1] {
	case 1:
		out.Reason = "rpm"
	case 2:
		out.Reason = "tpm"
	}
	return out
}

// Settle refunds or tops up after the request ends: reserved was pre-deducted, actual was used.
// Over-charged tokens are refunded; under-charged ones (actual > reserved) are not charged again: rate limiting is a soft guard and must not reject an already completed request over a top-up.
func (l *Limiter) Settle(ctx context.Context, keyID int64, lim Limit, reserved, actual int) {
	_, tk := bucketKeys(keyID)
	l.settle(ctx, tk, lim, reserved, actual)
}

func (l *Limiter) settle(ctx context.Context, tk string, lim Limit, reserved, actual int) {
	// Never give back more than was taken. A reservation above the limit only took the limit.
	actual, reserved = max(actual, 0), min(reserved, lim.TPM)
	if lim.TPM <= 0 || reserved <= actual {
		return
	}
	// A failed refund only affects precision, not correctness, so the error is ignored
	if err := l.refund.Run(ctx, l.client, []string{tk}, lim.TPM, reserved-actual).Err(); err != nil {
		l.local.refund(tk, lim.TPM, reserved-actual) // Redis down: the charge was probably taken locally
	}
}

// ---- local fallback limiter ----

type localBucket struct {
	tokens float64
	last   time.Time
}

type localLimiter struct {
	mu      sync.Mutex
	buckets map[string]*localBucket
}

func newLocalLimiter() *localLimiter {
	return &localLimiter{buckets: make(map[string]*localBucket)}
}

func (l *localLimiter) take(name string, cap int, perMin int, cost float64, now time.Time) (ok bool, wait time.Duration, left float64) {
	b := l.buckets[name]
	if b == nil {
		b = &localBucket{tokens: float64(cap), last: now}
		l.buckets[name] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * rate(perMin)
	if b.tokens > float64(cap) {
		b.tokens = float64(cap)
	}
	b.last = now
	need := cost
	if need > float64(cap) {
		need = float64(cap)
	}
	if b.tokens < need {
		return false, time.Duration((need - b.tokens) / rate(perMin) * float64(time.Second)), b.tokens
	}
	return true, 0, b.tokens
}

// refund returns tokens to a local bucket (not above capacity), like the Redis refund script.
func (l *localLimiter) refund(tk string, cap, amount int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b := l.buckets[tk]; b != nil {
		b.tokens = min(float64(cap), b.tokens+float64(amount))
	}
}

// allow has the same semantics as the Lua script: both buckets are charged only if both have enough.
func (l *localLimiter) allow(rk, tk string, lim Limit, est int) Result {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	res := Result{Allowed: true}
	var rWait, tWait time.Duration
	var rOK, tOK = true, true
	if lim.RPM > 0 {
		rOK, rWait, _ = l.take(rk, lim.RPM, lim.RPM, 1, now)
	}
	if lim.TPM > 0 {
		tOK, tWait, _ = l.take(tk, lim.TPM, lim.TPM, float64(est), now)
	}
	if !rOK || !tOK {
		res.Allowed = false
		if !rOK {
			res.Reason, res.RetryAfter = "rpm", rWait
		} else {
			res.Reason, res.RetryAfter = "tpm", tWait
		}
		return res
	}
	if lim.RPM > 0 {
		l.buckets[rk].tokens--
	}
	if lim.TPM > 0 {
		c := float64(est)
		if c > float64(lim.TPM) {
			c = float64(lim.TPM)
		}
		l.buckets[tk].tokens -= c
	}
	return res
}
