package cache

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func body(t *testing.T, s string) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestKeyIgnoresFieldOrderAndWhitespace(t *testing.T) {
	a, _ := Key(1, "embeddings", "emb", body(t, `{"model":"emb","input":"hello world"}`))
	b, _ := Key(1, "embeddings", "emb", body(t, `{ "input" : "hello world",   "model":"emb" }`))
	if a != b {
		t.Fatal("field order / whitespace must not change the key")
	}
}

func TestKeyDiffersByContentOrgAndKind(t *testing.T) {
	base, _ := Key(1, "embeddings", "emb", body(t, `{"input":"a"}`))
	for name, k := range map[string]func() (string, error){
		"input": func() (string, error) { return Key(1, "embeddings", "emb", body(t, `{"input":"b"}`)) },
		"org":   func() (string, error) { return Key(2, "embeddings", "emb", body(t, `{"input":"a"}`)) },
		"alias": func() (string, error) { return Key(1, "embeddings", "other", body(t, `{"input":"a"}`)) },
		"kind":  func() (string, error) { return Key(1, "chat", "emb", body(t, `{"input":"a"}`)) },
		"param": func() (string, error) { return Key(1, "embeddings", "emb", body(t, `{"input":"a","dimensions":8}`)) },
	} {
		got, _ := k()
		if got == base {
			t.Errorf("key must differ by %s", name)
		}
	}
}

func TestGetSetAndTTL(t *testing.T) {
	s := New(testutil.NewRedis(t), 300*time.Millisecond)
	ctx := context.Background()
	if _, ok := s.Get(ctx, "cache:x"); ok {
		t.Fatal("empty cache must miss")
	}
	if err := s.Set(ctx, "cache:x", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if v, ok := s.Get(ctx, "cache:x"); !ok || string(v) != "v" {
		t.Fatalf("got %q %v", v, ok)
	}
	time.Sleep(450 * time.Millisecond)
	if _, ok := s.Get(ctx, "cache:x"); ok {
		t.Fatal("entry must expire after the TTL")
	}
}
