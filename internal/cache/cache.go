// Package cache implements the response cache in Redis: an exact-match cache (Store) and, on top of it and off by
// default, a semantic cache (Semantic).
//
// The exact cache key is a SHA-256 of the normalized request (org, model alias and every request field), so only a
// byte-for-byte equivalent request is a hit. The semantic cache can also answer a request whose last user message
// merely means the same as an earlier one. That can return a wrong answer, so it is opt-in, limited to temperature-0
// chat, and its threshold must be chosen by measuring false hits (see loadtest/results.md).
package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const maxValueBytes = 1 << 20

// Store is the exact-match response cache in Redis.
type Store struct {
	rdb redis.Cmdable
	ttl time.Duration
}

// New returns a cache whose entries expire after ttl.
func New(rdb redis.Cmdable, ttl time.Duration) *Store { return &Store{rdb: rdb, ttl: ttl} }

// Key builds the cache key. Maps are marshaled with sorted keys and every raw value is compacted, so field order and
// whitespace in the client's JSON do not change the key. The org id is part of the key so tenants never share entries.
func Key(orgID int64, kind, alias string, body map[string]json.RawMessage) (string, error) {
	norm := make(map[string]json.RawMessage, len(body))
	for k, v := range body {
		var buf bytes.Buffer
		if err := json.Compact(&buf, v); err != nil {
			return "", fmt.Errorf("normalize field %q: %w", k, err)
		}
		norm[k] = buf.Bytes()
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return "", fmt.Errorf("marshal normalized body: %w", err)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d|%s|%s|", orgID, kind, alias)
	h.Write(b)
	return "cache:" + hex.EncodeToString(h.Sum(nil)), nil
}

// Get returns the cached response body. Any Redis error is treated as a miss.
func (s *Store) Get(ctx context.Context, key string) ([]byte, bool) {
	v, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	return v, true
}

// Set stores a response body (ignored when it is too large). Errors only cost a future cache miss.
func (s *Store) Set(ctx context.Context, key string, val []byte) error {
	if len(val) > maxValueBytes {
		return nil
	}
	if err := s.rdb.Set(ctx, key, val, s.ttl).Err(); err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("write cache: %w", err)
	}
	return nil
}
