// Package idempotency implements Idempotency-Key handling on Redis:
// when a client retries after a timeout with the same key, a finished result is replayed instead of calling upstream and billing again.
package idempotency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// DefaultInProgressTTL is the lifetime of the in-progress placeholder when none is set: longer than the longest
	// request but not unlimited, so a crashed instance cannot lock the key forever. The gateway sets it from
	// api.Options.StaleAfter, which is derived from the longest a request can run.
	DefaultInProgressTTL = 10 * time.Minute
	// Keep the result for 24 hours after completion (per the design doc).
	doneTTL = 24 * time.Hour
)

// Outcome is the result of Begin.
type Outcome int

const (
	Acquired   Outcome = iota // first time this key is seen; the caller proceeds and finishes with Complete or Abort
	InProgress                // a request with the same key is still being processed -> 409
	Replay                    // already finished; replay the Record
	Mismatch                  // same key but different request content -> 422
)

// Record is a response that was saved and can be replayed later.
type Record struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Body        []byte `json:"body"`
}

type entry struct {
	State       string  `json:"state"` // "in_progress" | "done"
	Fingerprint string  `json:"fp"`
	Rec         *Record `json:"rec,omitempty"`
}

// Store records idempotent requests in Redis.
type Store struct {
	rdb redis.Cmdable
	// InProgressTTL is how long a request may hold its key before the placeholder expires. It must be longer than
	// any request can run, or a retry would be let through while the first attempt is still running.
	InProgressTTL time.Duration
}

// New returns an idempotency store on top of Redis.
func New(rdb redis.Cmdable) *Store { return &Store{rdb: rdb, InProgressTTL: DefaultInProgressTTL} }

func redisKey(keyID int64, idemKey string) string {
	// The key includes key_id so different API keys never interfere even if they use the same Idempotency-Key.
	return fmt.Sprintf("idem:%d:%s", keyID, idemKey)
}

// Fingerprint hashes the request body to detect misuse where the same idempotency key is sent with different content.
func Fingerprint(body []byte) string {
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

// Begin tries to claim the key. The core is SET NX: Redis guarantees that among concurrent requests only one set succeeds.
func (s *Store) Begin(ctx context.Context, keyID int64, idemKey, fp string) (Outcome, *Record, error) {
	k := redisKey(keyID, idemKey)
	placeholder, _ := json.Marshal(entry{State: "in_progress", Fingerprint: fp})
	ok, err := s.rdb.SetNX(ctx, k, placeholder, s.InProgressTTL).Result()
	if err != nil {
		return 0, nil, fmt.Errorf("claim idempotency key: %w", err)
	}
	if ok {
		return Acquired, nil, nil
	}
	raw, err := s.rdb.Get(ctx, k).Bytes()
	if err == redis.Nil {
		// the placeholder expired between the two commands: treat this as a new request and try to claim again
		return s.Begin(ctx, keyID, idemKey, fp)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("read idempotency record: %w", err)
	}
	var e entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return 0, nil, fmt.Errorf("parse idempotency record: %w", err)
	}
	if e.Fingerprint != fp {
		return Mismatch, nil, nil
	}
	if e.State == "done" && e.Rec != nil {
		return Replay, e.Rec, nil
	}
	return InProgress, nil, nil
}

// Complete turns the placeholder into "done + response".
func (s *Store) Complete(ctx context.Context, keyID int64, idemKey, fp string, rec Record) error {
	b, err := json.Marshal(entry{State: "done", Fingerprint: fp, Rec: &rec})
	if err != nil {
		return fmt.Errorf("marshal idempotent response: %w", err)
	}
	if err := s.rdb.Set(ctx, redisKey(keyID, idemKey), b, doneTTL).Err(); err != nil {
		return fmt.Errorf("save idempotent response: %w", err)
	}
	return nil
}

// Abort removes the placeholder when the request failed (there is no successful result to cache) so the client can retry with the same key.
func (s *Store) Abort(ctx context.Context, keyID int64, idemKey string) {
	_ = s.rdb.Del(ctx, redisKey(keyID, idemKey)).Err()
}
