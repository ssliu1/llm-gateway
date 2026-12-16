package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Semantic is the semantic layer on top of the exact-match cache: it finds an earlier request whose question means
// nearly the same as this one, measured by the cosine similarity of their embeddings, and points at that request's
// exact-cache entry.
//
// It stores no responses itself. Each entry is a vector plus the exact-cache key of the response, so an answer
// exists once (in the exact cache) and expires once; when it has expired, a semantic match on it is simply a miss.
//
// Requests are only compared inside a bucket: everything in the request except the text of the last user message
// must be identical (org, model alias, system prompt, earlier turns, temperature, max_tokens, tools...). A similar
// question asked with a different system prompt or under another tenant can never be served the other's answer.
// Inside a bucket the newest MaxEntries entries are scanned one by one. That is O(n) per lookup, which is fine for a
// bounded bucket and avoids needing a vector index (Redis Stack) in the stack.
type Semantic struct {
	rdb        redis.Cmdable
	ttl        time.Duration
	Threshold  float64 // a match needs cosine similarity >= Threshold
	MaxEntries int     // newest entries kept per bucket
}

// NewSemantic returns a semantic cache whose buckets expire ttl after their last write.
func NewSemantic(rdb redis.Cmdable, ttl time.Duration, threshold float64) *Semantic {
	return &Semantic{rdb: rdb, ttl: ttl, Threshold: threshold, MaxEntries: 200}
}

// semanticEntry is one element of a bucket list.
type semanticEntry struct {
	Key string    `json:"k"` // exact-cache key of the response
	Vec []float32 `json:"v"` // float32 halves the stored size; the precision lost does not matter for a threshold
}

// SemanticKey returns the bucket of a chat request and the text to embed: the content of the last message, which
// must be a plain-string user message. ok is false for requests the semantic cache does not handle (no messages,
// last message not from the user, multi-part content).
func SemanticKey(orgID int64, alias string, body map[string]json.RawMessage) (bucket, query string, ok bool) {
	var msgs []json.RawMessage
	if json.Unmarshal(body["messages"], &msgs) != nil || len(msgs) == 0 {
		return "", "", false
	}
	var last map[string]json.RawMessage
	if json.Unmarshal(msgs[len(msgs)-1], &last) != nil {
		return "", "", false
	}
	var role string
	if json.Unmarshal(last["role"], &role) != nil || role != "user" {
		return "", "", false
	}
	if json.Unmarshal(last["content"], &query) != nil || strings.TrimSpace(query) == "" {
		return "", "", false
	}
	// The bucket is the exact-cache key of the request with the last message's content taken out; every other field
	// of the last message (role, name...) stays in it.
	delete(last, "content")
	rest := make(map[string]json.RawMessage, len(body)+1)
	for k, v := range body {
		rest[k] = v
	}
	var err error
	if rest["messages"], err = json.Marshal(msgs[:len(msgs)-1]); err != nil {
		return "", "", false
	}
	if rest["\x00last"], err = json.Marshal(last); err != nil { // a name no client field can have
		return "", "", false
	}
	k, err := Key(orgID, "chat-semantic", alias, rest)
	if err != nil {
		return "", "", false
	}
	return "s" + k, query, true // "scache:<hash>"
}

// Lookup returns the exact-cache key of the most similar entry in the bucket, if its similarity reaches the threshold.
func (s *Semantic) Lookup(ctx context.Context, bucket string, vec []float64) (key string, score float64, found bool, err error) {
	raw, err := s.rdb.LRange(ctx, bucket, 0, -1).Result()
	if err != nil {
		return "", 0, false, fmt.Errorf("read semantic bucket: %w", err)
	}
	best := -2.0
	for _, r := range raw {
		var e semanticEntry
		if json.Unmarshal([]byte(r), &e) != nil {
			continue
		}
		if sim := Cosine(vec, e.Vec); sim > best {
			best, key = sim, e.Key
		}
	}
	if best >= s.Threshold {
		return key, best, true, nil
	}
	return "", best, false, nil
}

// Add records that the response to a question with this vector is stored under the exact-cache key. The list is
// trimmed to the newest MaxEntries entries, so a busy bucket costs a bounded scan.
func (s *Semantic) Add(ctx context.Context, bucket string, vec []float64, key string) error {
	v := make([]float32, len(vec))
	for i, x := range vec {
		v[i] = float32(x)
	}
	b, err := json.Marshal(semanticEntry{Key: key, Vec: v})
	if err != nil {
		return fmt.Errorf("encode semantic entry: %w", err)
	}
	pipe := s.rdb.TxPipeline()
	pipe.LPush(ctx, bucket, b)
	pipe.LTrim(ctx, bucket, 0, int64(s.MaxEntries-1))
	pipe.PExpire(ctx, bucket, s.ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("write semantic entry: %w", err)
	}
	return nil
}

// Cosine returns the cosine similarity of two vectors, or -1 when they differ in length or one is all zeros
// (a vector from another embedding model, or a text with no words, never matches).
func Cosine[A, B float32 | float64](a []A, b []B) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return -1
	}
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		na += x * x
		nb += y * y
	}
	if na == 0 || nb == 0 {
		return -1
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
