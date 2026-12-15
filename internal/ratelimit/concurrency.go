package ratelimit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// acquireScript tries to take one concurrency slot.
//
// Why a semaphore in addition to RPM: a streaming request can run for a minute, so RPM cannot bound how many
// requests are in flight at the same time.
//
// Why a sorted set with expiry timestamps instead of a plain counter: if a gateway instance crashes it never
// releases its slots, and a counter would leak them forever. Here every slot is a member whose score is its
// expiry time; stale members are removed before counting, so slots held by a dead instance come back by themselves.
//
// KEYS[1]=semaphore key; ARGV: limit ttlMs member. Returns {acquired(1/0), currentInUse}.
const acquireScript = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
local n = redis.call('ZCARD', KEYS[1])
if n >= tonumber(ARGV[1]) then
  return {0, n}
end
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[2]), ARGV[3])
redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[2]) + 1000)
return {1, n + 1}
`

// Semaphore limits the number of in-flight requests per API key across all gateway instances.
type Semaphore struct {
	client redis.Scripter
	rdb    redis.Cmdable
	script *redis.Script
	ttl    time.Duration // how long a slot lives if it is never released (crash protection)

	mu    sync.Mutex
	local map[int64]int // fallback counters when Redis is unavailable
}

// NewSemaphore creates a semaphore. ttl should be longer than the longest expected request.
func NewSemaphore(rdb redis.UniversalClient, ttl time.Duration) *Semaphore {
	return &Semaphore{client: rdb, rdb: rdb, script: redis.NewScript(acquireScript), ttl: ttl, local: map[int64]int{}}
}

// Slot is a held concurrency slot; Release must be called exactly once when the request ends.
type Slot struct {
	s      *Semaphore
	keyID  int64
	member string
	local  bool
}

// The braces are a Redis Cluster hash tag, like the rate-limit buckets.
func semKey(keyID int64) string { return "sem:{" + strconv.FormatInt(keyID, 10) + "}" }

// Acquire takes a slot if fewer than limit requests are in flight for the key. limit <= 0 means unlimited.
// When Redis is unavailable it fails open and counts in-process instead.
// The returned bool is false when the limit is reached; degraded reports that the local fallback was used.
func (s *Semaphore) Acquire(ctx context.Context, keyID int64, limit int) (slot *Slot, ok bool, degraded bool) {
	if limit <= 0 {
		return nil, true, false
	}
	buf := make([]byte, 8)
	rand.Read(buf)
	member := hex.EncodeToString(buf)

	res, err := s.script.Run(ctx, s.client, []string{semKey(keyID)}, limit, s.ttl.Milliseconds(), member).Int64Slice()
	if err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.local[keyID] >= limit {
			return nil, false, true
		}
		s.local[keyID]++
		return &Slot{s: s, keyID: keyID, local: true}, true, true
	}
	if res[0] != 1 {
		return nil, false, false
	}
	return &Slot{s: s, keyID: keyID, member: member}, true, false
}

// Release gives the slot back. A nil Slot (unlimited key) is a no-op. A failed Redis call is not fatal:
// the slot expires on its own after ttl.
func (sl *Slot) Release(ctx context.Context) {
	if sl == nil {
		return
	}
	if sl.local {
		sl.s.mu.Lock()
		if sl.s.local[sl.keyID] > 0 {
			sl.s.local[sl.keyID]--
		}
		sl.s.mu.Unlock()
		return
	}
	_ = sl.s.rdb.ZRem(ctx, semKey(sl.keyID), sl.member).Err()
}
