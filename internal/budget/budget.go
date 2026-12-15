// Package budget tracks per-key spending in Redis and rejects requests once a daily or monthly budget is used up.
//
// Budget is a soft limit (risk control): it is fast and slightly imprecise. Concurrent requests that all pass the
// check before any of them records its cost may overshoot by a little. The hard, exact limit is the org balance in MySQL.
package budget

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Store keeps per-key daily and monthly spend counters in Redis.
type Store struct {
	rdb redis.Cmdable
}

// New returns a budget store on top of Redis.
func New(rdb redis.Cmdable) *Store { return &Store{rdb: rdb} }

// Counters are keyed by UTC calendar day / month, so they reset by themselves when the period changes;
// the TTL only exists to clean up old keys.
func keys(keyID int64, now time.Time) (daily, monthly string) {
	now = now.UTC()
	return fmt.Sprintf("budget:%d:d:%s", keyID, now.Format("20060102")),
		fmt.Sprintf("budget:%d:m:%s", keyID, now.Format("200601"))
}

// Exceeded reports which budget ("daily" or "monthly") is used up, or "" if there is room.
// A limit of 0 means unlimited. Errors (Redis down) are returned so the caller can fail open.
func (s *Store) Exceeded(ctx context.Context, keyID, dailyLimit, monthlyLimit int64, now time.Time) (string, error) {
	if dailyLimit <= 0 && monthlyLimit <= 0 {
		return "", nil
	}
	dk, mk := keys(keyID, now)
	vals, err := s.rdb.MGet(ctx, dk, mk).Result()
	if err != nil {
		return "", fmt.Errorf("read budget counters: %w", err)
	}
	if dailyLimit > 0 && asInt(vals[0]) >= dailyLimit {
		return "daily", nil
	}
	if monthlyLimit > 0 && asInt(vals[1]) >= monthlyLimit {
		return "monthly", nil
	}
	return "", nil
}

// Add records the actual cost of a finished request.
func (s *Store) Add(ctx context.Context, keyID, cost int64, now time.Time) error {
	if cost <= 0 {
		return nil
	}
	dk, mk := keys(keyID, now)
	pipe := s.rdb.Pipeline()
	pipe.IncrBy(ctx, dk, cost)
	pipe.Expire(ctx, dk, 48*time.Hour)
	pipe.IncrBy(ctx, mk, cost)
	pipe.Expire(ctx, mk, 40*24*time.Hour)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("record budget spend: %w", err)
	}
	return nil
}

func asInt(v any) int64 {
	s, ok := v.(string)
	if !ok {
		return 0
	}
	var n int64
	if _, err := fmt.Sscan(s, &n); err != nil {
		return 0 // an unparsable counter is treated as zero spend
	}
	return n
}
