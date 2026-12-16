package cache

import (
	"context"
	"encoding/binary"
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
	key, best := bestMatch(raw, vec)
	if best >= s.Threshold {
		return key, best, true, nil
	}
	return "", best, false, nil
}

// A bucket entry is binary: a 2-byte big-endian key length, the exact-cache key, then the vector as little-endian
// float32 values. A lookup reads a whole bucket (up to MaxEntries entries), so decoding speed matters: the first
// version stored JSON, and decoding 200 entries of 256 numbers took about 3.5 ms of CPU per lookup (see
// BenchmarkSemanticScan). float32 also halves the size; the precision lost does not matter for a threshold.

// encodeEntry encodes one bucket entry.
func encodeEntry(key string, vec []float64) []byte {
	b := make([]byte, 2+len(key)+4*len(vec))
	binary.BigEndian.PutUint16(b, uint16(len(key)))
	copy(b[2:], key)
	for i, x := range vec {
		binary.LittleEndian.PutUint32(b[2+len(key)+4*i:], math.Float32bits(float32(x)))
	}
	return b
}

// bestMatch returns the key of the entry most similar to vec and its similarity, reading each vector straight from
// the encoded bytes. Malformed entries, and entries of another length (another embedding model), are skipped.
func bestMatch(raw []string, vec []float64) (key string, best float64) {
	best = -2
	var nq float64
	for _, x := range vec {
		nq += x * x
	}
	for _, r := range raw {
		if len(r) < 2 {
			continue
		}
		kl := int(binary.BigEndian.Uint16([]byte(r[:2])))
		if len(r) != 2+kl+4*len(vec) {
			continue
		}
		data := r[2+kl:]
		var dot, ne float64
		for i := range vec {
			e := float64(math.Float32frombits(binary.LittleEndian.Uint32([]byte(data[4*i : 4*i+4]))))
			dot += vec[i] * e
			ne += e * e
		}
		if nq == 0 || ne == 0 {
			continue
		}
		if sim := dot / (math.Sqrt(nq) * math.Sqrt(ne)); sim > best {
			best, key = sim, r[2:2+kl]
		}
	}
	return key, best
}

// Add records that the response to a question with this vector is stored under the exact-cache key. The list is
// trimmed to the newest MaxEntries entries, so a busy bucket costs a bounded scan.
func (s *Semantic) Add(ctx context.Context, bucket string, vec []float64, key string) error {
	b := encodeEntry(key, vec)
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
