// Package idempotency 用 Redis 实现 Idempotency-Key 幂等：
// 客户端超时后用同一个 key 重试，已经完成的直接重放结果，不会重复调用上游、重复扣费。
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
	// 处理中占位的有效期：比最长请求超时长，但不能永久，防止实例崩溃后这个 key 被永远锁死。
	inProgressTTL = 10 * time.Minute
	// 完成后保留 24 小时（设计文档）。
	doneTTL = 24 * time.Hour
)

// Outcome 是 Begin 的结果。
type Outcome int

const (
	Acquired   Outcome = iota // 第一次见到这个 key，调用方应当继续处理，结束时调用 Complete 或 Abort
	InProgress                // 同一个 key 的请求还在处理中 -> 409
	Replay                    // 已完成，直接重放 Record
	Mismatch                  // 同一个 key 但请求内容不同 -> 422
)

// Record 是被保存、之后重放的响应。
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

type Store struct {
	rdb redis.Cmdable
}

func New(rdb redis.Cmdable) *Store { return &Store{rdb: rdb} }

func redisKey(keyID int64, idemKey string) string {
	// 键里带 key_id：不同 API Key 之间即使用了相同的 Idempotency-Key 也互不影响。
	return fmt.Sprintf("idem:%d:%s", keyID, idemKey)
}

// Fingerprint 对请求体做哈希，用来发现"同一个幂等键却换了请求内容"的误用。
func Fingerprint(body []byte) string {
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

// Begin 尝试占位。核心是 SET NX：Redis 保证并发的多个请求里只有一个能 set 成功。
func (s *Store) Begin(ctx context.Context, keyID int64, idemKey, fp string) (Outcome, *Record, error) {
	k := redisKey(keyID, idemKey)
	placeholder, _ := json.Marshal(entry{State: "in_progress", Fingerprint: fp})
	ok, err := s.rdb.SetNX(ctx, k, placeholder, inProgressTTL).Result()
	if err != nil {
		return 0, nil, fmt.Errorf("幂等占位: %w", err)
	}
	if ok {
		return Acquired, nil, nil
	}
	raw, err := s.rdb.Get(ctx, k).Bytes()
	if err == redis.Nil {
		// 占位恰好在两条命令之间过期了：当作新请求再抢一次
		return s.Begin(ctx, keyID, idemKey, fp)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("读取幂等记录: %w", err)
	}
	var e entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return 0, nil, fmt.Errorf("解析幂等记录: %w", err)
	}
	if e.Fingerprint != fp {
		return Mismatch, nil, nil
	}
	if e.State == "done" && e.Rec != nil {
		return Replay, e.Rec, nil
	}
	return InProgress, nil, nil
}

// Complete 把占位改成"已完成 + 响应"。
func (s *Store) Complete(ctx context.Context, keyID int64, idemKey, fp string, rec Record) error {
	b, err := json.Marshal(entry{State: "done", Fingerprint: fp, Rec: &rec})
	if err != nil {
		return fmt.Errorf("序列化幂等响应: %w", err)
	}
	if err := s.rdb.Set(ctx, redisKey(keyID, idemKey), b, doneTTL).Err(); err != nil {
		return fmt.Errorf("保存幂等响应: %w", err)
	}
	return nil
}

// Abort 在请求失败（没有可缓存的成功结果）时删掉占位，让客户端可以用同一个 key 重试。
func (s *Store) Abort(ctx context.Context, keyID int64, idemKey string) {
	_ = s.rdb.Del(ctx, redisKey(keyID, idemKey)).Err()
}
