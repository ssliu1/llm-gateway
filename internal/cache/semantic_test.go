package cache

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func TestSemanticKeyBucketsOnEverythingButTheLastQuestion(t *testing.T) {
	bucket := func(s string) (string, string, bool) { return SemanticKey(1, "m", body(t, s)) }

	b1, q1, ok1 := bucket(`{"model":"m","temperature":0,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"How do I reset my password?"}]}`)
	b2, q2, ok2 := bucket(`{"temperature":0, "model":"m","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"how can i reset my password"}]}`)
	if !ok1 || !ok2 || b1 != b2 || q1 != "How do I reset my password?" || q2 != "how can i reset my password" {
		t.Fatalf("same context must share a bucket: %q %q %v %v", b1, b2, q1, q2)
	}

	differ := map[string]string{
		"system prompt": `{"model":"m","temperature":0,"messages":[{"role":"system","content":"be verbose"},{"role":"user","content":"x"}]}`,
		"max_tokens":    `{"model":"m","temperature":0,"max_tokens":5,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"x"}]}`,
		"earlier turn":  `{"model":"m","temperature":0,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"x"}]}`,
		"message name":  `{"model":"m","temperature":0,"messages":[{"role":"system","content":"be brief"},{"role":"user","name":"bob","content":"x"}]}`,
	}
	for name, s := range differ {
		if b, _, ok := bucket(s); !ok || b == b1 {
			t.Errorf("%s: must get its own bucket (ok=%v)", name, ok)
		}
	}
	if b, _, _ := SemanticKey(2, "m", body(t, `{"model":"m","temperature":0,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"x"}]}`)); b == b1 {
		t.Error("another org must get its own bucket")
	}

	for name, s := range map[string]string{
		"no messages":       `{"model":"m"}`,
		"last is assistant": `{"model":"m","messages":[{"role":"assistant","content":"x"}]}`,
		"multi-part":        `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"x"}]}]}`,
		"blank question":    `{"model":"m","messages":[{"role":"user","content":"  "}]}`,
	} {
		if _, _, ok := bucket(s); ok {
			t.Errorf("%s: must not be handled by the semantic cache", name)
		}
	}
}

func TestCosine(t *testing.T) {
	if c := Cosine([]float64{1, 0}, []float32{1, 0}); c < 0.9999 {
		t.Fatalf("identical: %v", c)
	}
	if c := Cosine([]float64{1, 0}, []float64{0, 1}); c != 0 {
		t.Fatalf("orthogonal: %v", c)
	}
	if c := Cosine([]float64{1, 0}, []float64{1, 0, 0}); c != -1 {
		t.Fatalf("different lengths must never match: %v", c)
	}
	if c := Cosine([]float64{0, 0}, []float64{0, 0}); c != -1 {
		t.Fatalf("zero vectors must never match: %v", c)
	}
}

func TestSemanticLookupPicksTheBestMatchAboveTheThreshold(t *testing.T) {
	s := NewSemantic(testutil.NewRedis(t), time.Minute, 0.9)
	ctx := context.Background()
	if _, _, found, err := s.Lookup(ctx, "scache:b", []float64{1, 0}); err != nil || found {
		t.Fatalf("empty bucket: found=%v err=%v", found, err)
	}
	s.Add(ctx, "scache:b", []float64{0.8, 0.6}, "cache:far")    // cos 0.8
	s.Add(ctx, "scache:b", []float64{0.95, 0.31}, "cache:near") // cos ~0.95
	key, score, found, err := s.Lookup(ctx, "scache:b", []float64{1, 0})
	if err != nil || !found || key != "cache:near" || score < 0.94 {
		t.Fatalf("key=%q score=%v found=%v err=%v", key, score, found, err)
	}
	if _, score, found, _ := s.Lookup(ctx, "scache:b", []float64{0, 1}); found {
		t.Fatalf("best similarity %v is below the threshold and must miss", score)
	}
	if _, _, found, _ := s.Lookup(ctx, "scache:other", []float64{1, 0}); found {
		t.Fatal("entries must not leak across buckets")
	}
}

func TestSemanticBucketKeepsTheNewestEntriesUnderConcurrentWrites(t *testing.T) {
	rdb := testutil.NewRedis(t)
	s := NewSemantic(rdb, time.Minute, 0.9)
	s.MaxEntries = 10
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Add(ctx, "scache:b", []float64{0, 1}, "cache:old"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	s.Add(ctx, "scache:b", []float64{1, 0}, "cache:new")
	if n := rdb.LLen(ctx, "scache:b").Val(); n != 10 {
		t.Fatalf("bucket must be trimmed to MaxEntries, has %d", n)
	}
	if ttl := rdb.PTTL(ctx, "scache:b").Val(); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("bucket must expire, ttl=%v", ttl)
	}
	if key, _, found, _ := s.Lookup(ctx, "scache:b", []float64{1, 0}); !found || key != "cache:new" {
		t.Fatalf("newest entry must be found: %q %v", key, found)
	}
}

func TestSemanticSkipsMalformedAndForeignEntries(t *testing.T) {
	rdb := testutil.NewRedis(t)
	s := NewSemantic(rdb, time.Minute, 0.5)
	ctx := context.Background()
	for _, junk := range []string{"", "x", "\xff\xffshort", `{"k":"cache:json","v":[1,0]}`} {
		rdb.LPush(ctx, "scache:b", junk)
	}
	s.Add(ctx, "scache:b", []float64{1, 0, 0}, "cache:other-model") // 3 dimensions: another embedding model
	if _, _, found, err := s.Lookup(ctx, "scache:b", []float64{1, 0}); err != nil || found {
		t.Fatalf("malformed or foreign entries must never match: found=%v err=%v", found, err)
	}
	s.Add(ctx, "scache:b", []float64{1, 0}, "cache:good")
	if key, _, found, _ := s.Lookup(ctx, "scache:b", []float64{1, 0}); !found || key != "cache:good" {
		t.Fatalf("a good entry next to junk must still be found: %q %v", key, found)
	}
}
