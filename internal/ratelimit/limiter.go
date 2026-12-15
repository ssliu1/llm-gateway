// Package ratelimit 实现分布式限流：Redis + Lua 令牌桶（RPM / TPM）。
package ratelimit

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// takeScript 一次性检查并扣减两个令牌桶（请求数桶 + token 桶），要么都扣、要么都不扣。
//
// 为什么用 Lua：令牌桶是"读当前令牌 → 按时间补充 → 判断 → 扣减 → 写回"，
// 如果在 Go 里分几条命令做，多个网关实例并发时会读到同一份旧值而一起放行（超发）。
// Redis 执行 Lua 脚本是原子的，整个过程不会被别的请求打断，所以多实例也不会超发。
//
// 为什么用 Redis TIME：用各实例本地时钟会有漂移，同一个桶被不同实例用不同时间补充会不准。
//
// KEYS[1]=请求桶 KEYS[2]=token 桶
// ARGV: reqCap reqRate(每秒补充) tokCap tokRate tokCost
// reqCap/tokCap 为 0 表示该维度不限流。请求桶每次固定扣 1。
// 返回 {allowed(1/0), 被拒维度(0 无 1 rpm 2 tpm), 等待毫秒, 请求桶剩余, token 桶剩余}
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
  -- 单次请求的预估超过桶容量时，只要求桶是满的，避免永远放不进去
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

-- 无论放行与否都写回补充后的状态；TTL 设为"补满所需时间"的两倍，空闲的桶会自动过期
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

// refundScript 把多预扣的 token 退回桶里（不超过容量）。
// KEYS[1]=token 桶 ARGV: cap amount
const refundScript = `
local d = redis.call('HGET', KEYS[1], 'tokens')
if not d then return 0 end
local cap = tonumber(ARGV[1])
local tokens = math.min(cap, tonumber(d) + tonumber(ARGV[2]))
redis.call('HSET', KEYS[1], 'tokens', tostring(tokens))
return 1
`

// Limit 是一个 Key 的限流配置，0 表示该维度不限。
type Limit struct {
	RPM int
	TPM int
}

// Result 是一次检查的结果。
type Result struct {
	Allowed    bool
	Reason     string        // 被拒时是 "rpm" 或 "tpm"
	RetryAfter time.Duration // 被拒时建议多久后重试
	RPMLeft    int
	TPMLeft    int
	Degraded   bool // true 表示 Redis 不可用，用的是本地兜底限流
}

// Limiter 是分布式限流器。Redis 不可用时 fail-open（放行），并改用本机的令牌桶兜底，
// 这样单个实例仍有基本保护，而不是完全不限流。
type Limiter struct {
	client redis.Scripter
	take   *redis.Script
	refund *redis.Script
	local  *localLimiter
}

// New 创建限流器。go-redis 的 Script 会先用 EVALSHA，脚本不在服务端缓存时自动回退到 EVAL。
func New(client redis.Scripter) *Limiter {
	return &Limiter{
		client: client,
		take:   redis.NewScript(takeScript),
		refund: redis.NewScript(refundScript),
		local:  newLocalLimiter(),
	}
}

func bucketKeys(keyID int64) (string, string) {
	// 花括号是 Redis Cluster 的 hash tag，保证同一个 Key 的两个桶落在同一个分片，Lua 才能同时操作。
	return fmt.Sprintf("rl:{%d}:rpm", keyID), fmt.Sprintf("rl:{%d}:tpm", keyID)
}

func rate(perMinute int) float64 { return float64(perMinute) / 60.0 }

// Allow 检查并预扣：请求数扣 1，token 扣 estTokens（估算的输入 + max_tokens）。
func (l *Limiter) Allow(ctx context.Context, keyID int64, lim Limit, estTokens int) Result {
	if lim.RPM <= 0 && lim.TPM <= 0 {
		return Result{Allowed: true}
	}
	rk, tk := bucketKeys(keyID)
	res, err := l.take.Run(ctx, l.client, []string{rk, tk},
		lim.RPM, strconv.FormatFloat(rate(lim.RPM), 'f', 6, 64),
		lim.TPM, strconv.FormatFloat(rate(lim.TPM), 'f', 6, 64),
		estTokens).Int64Slice()
	if err != nil {
		// fail-open：Redis 出问题时不要让所有请求失败，改用本地限流兜底
		r := l.local.allow(keyID, lim, estTokens)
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

// Settle 在请求结束后多退少补：预扣了 reserved，实际用了 actual。
// 多扣的退回；少扣的（actual > reserved）不再补扣——限流是软保护，不为补扣去拒绝已经完成的请求。
func (l *Limiter) Settle(ctx context.Context, keyID int64, lim Limit, reserved, actual int) {
	if lim.TPM <= 0 || reserved <= actual {
		return
	}
	_, tk := bucketKeys(keyID)
	// 退款失败只影响精度，不影响正确性，忽略错误
	_ = l.refund.Run(ctx, l.client, []string{tk}, lim.TPM, reserved-actual).Err()
}

// ---- 本地兜底限流 ----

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

// allow 的语义和 Lua 脚本一致：两个桶都够才都扣。
func (l *localLimiter) allow(keyID int64, lim Limit, est int) Result {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	rk, tk := bucketKeys(keyID)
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
