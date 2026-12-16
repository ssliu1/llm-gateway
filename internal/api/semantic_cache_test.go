package api_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

// ask builds a cacheable chat request (temperature 0, non-streaming) with one user message.
func ask(question string) string {
	return fmt.Sprintf(`{"model":"chat-default","temperature":0,"max_tokens":5,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":%q}]}`, question)
}

func TestSemanticCacheServesAParaphraseForFree(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000, semantic: 0.8})
	calls := func() int64 { return e.mocks[0].Requests() } // chat and embedding calls both count

	first := do("/v1/chat/completions", ask("How do I reset my password?"), nil)
	b1 := readAll(t, first)
	if first.StatusCode != 200 || first.Header.Get("X-Cache") != "" || calls() != 2 {
		t.Fatalf("first: status=%d cache=%q upstream calls=%d (want embedding + chat)", first.StatusCode, first.Header.Get("X-Cache"), calls())
	}
	time.Sleep(100 * time.Millisecond) // the cache is written during wrap-up
	balance, _ := account(t, e)

	second := do("/v1/chat/completions", ask("how do i reset my password"), nil)
	b2 := readAll(t, second)
	if second.StatusCode != 200 || second.Header.Get("X-Cache") != "SEMANTIC-HIT" || b2 != b1 {
		t.Fatalf("paraphrase: status=%d headers=%v", second.StatusCode, second.Header)
	}
	if sim := second.Header.Get("X-Cache-Similarity"); sim == "" || sim < "0.8" {
		t.Fatalf("similarity header %q", sim)
	}
	if calls() != 3 {
		t.Fatalf("a semantic hit costs one embedding call and no chat call; upstream calls=%d, want 3", calls())
	}
	time.Sleep(100 * time.Millisecond)
	if after, _ := account(t, e); after != balance {
		t.Fatalf("a semantic hit must not be charged: %d -> %d", balance, after)
	}

	// The paraphrase was stored under its own exact key, so asking it again needs no embedding.
	third := do("/v1/chat/completions", ask("how do i reset my password"), nil)
	if b3 := readAll(t, third); third.Header.Get("X-Cache") != "HIT" || b3 != b1 || calls() != 3 {
		t.Fatalf("repeat of the paraphrase: cache=%q upstream calls=%d", third.Header.Get("X-Cache"), calls())
	}

	other := do("/v1/chat/completions", ask("What is the capital of France?"), nil)
	readAll(t, other)
	if other.StatusCode != 200 || other.Header.Get("X-Cache") != "" || calls() != 5 {
		t.Fatalf("unrelated question must go upstream: cache=%q upstream calls=%d", other.Header.Get("X-Cache"), calls())
	}
}

func TestSemanticCacheSkipsRequestsItMustNotServe(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000, semantic: 0.5})
	readAll(t, do("/v1/chat/completions", ask("How do I reset my password?"), nil))
	time.Sleep(100 * time.Millisecond)

	cases := map[string]string{
		"no temperature": `{"model":"chat-default","max_tokens":5,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"how do i reset my password"}]}`,
		"temperature 1":  `{"model":"chat-default","temperature":1,"max_tokens":5,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"how do i reset my password"}]}`,
		"stream":         `{"model":"chat-default","temperature":0,"stream":true,"max_tokens":5,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"how do i reset my password"}]}`,
	}
	for name, body := range cases {
		before := e.mocks[0].Requests()
		r := do("/v1/chat/completions", body, nil)
		readAll(t, r)
		if r.StatusCode != 200 || r.Header.Get("X-Cache") != "" || e.mocks[0].Requests()-before != 1 {
			t.Errorf("%s: cache=%q upstream calls=%d (want 1 chat call and no embedding)", name, r.Header.Get("X-Cache"), e.mocks[0].Requests()-before)
		}
	}

	// Same question under another system prompt: embedded, but compared in another bucket, so a miss.
	before := e.mocks[0].Requests()
	r := do("/v1/chat/completions", `{"model":"chat-default","temperature":0,"max_tokens":5,"messages":[{"role":"system","content":"answer in French"},{"role":"user","content":"how do i reset my password"}]}`, nil)
	readAll(t, r)
	if r.Header.Get("X-Cache") != "" || e.mocks[0].Requests()-before != 2 {
		t.Fatalf("another system prompt: cache=%q upstream calls=%d", r.Header.Get("X-Cache"), e.mocks[0].Requests()-before)
	}
}

func TestSemanticCacheEmbeddingTimeoutIsAMiss(t *testing.T) {
	// Embeddings go to provider 2, which hangs; chat goes to provider 1.
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000, semantic: 0.5, providers: 2, semanticProvider: 2})
	e.h.Opt.SemanticEmbedTimeout = 200 * time.Millisecond
	e.mocks[1].SetFaults(mockprovider.Faults{Hang: true})

	start := time.Now()
	r := do("/v1/chat/completions", ask("How do I reset my password?"), nil)
	body := readAll(t, r)
	if r.StatusCode != 200 || r.Header.Get("X-Cache") != "" || !strings.Contains(body, "chat.completion") {
		t.Fatalf("status=%d cache=%q body=%s", r.StatusCode, r.Header.Get("X-Cache"), body)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("a hanging embedding must only cost the embedding timeout, took %v", took)
	}
	time.Sleep(100 * time.Millisecond)
	// Nothing was added to a bucket (no vector), but the exact cache still works.
	r = do("/v1/chat/completions", ask("How do I reset my password?"), nil)
	readAll(t, r)
	if r.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("exact repeat must still hit the exact cache, got %q", r.Header.Get("X-Cache"))
	}
}

func TestSemanticCacheConcurrentParaphrases(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 50_000_000, semantic: 0.8})
	readAll(t, do("/v1/chat/completions", ask("How do I reset my password?"), nil))
	time.Sleep(100 * time.Millisecond)
	balance, _ := account(t, e)

	variants := []string{"how do i reset my password", "How do I reset my password", "how do I reset my password??", "HOW DO I RESET MY PASSWORD"}
	var wg sync.WaitGroup
	var mu sync.Mutex
	hits := 0
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(q string) {
			defer wg.Done()
			r := do("/v1/chat/completions", ask(q), nil)
			readAll(t, r)
			mu.Lock()
			defer mu.Unlock()
			if r.StatusCode != 200 {
				t.Errorf("status %d", r.StatusCode)
			}
			if c := r.Header.Get("X-Cache"); c == "SEMANTIC-HIT" || c == "HIT" {
				hits++
			}
		}(variants[i%len(variants)])
	}
	wg.Wait()
	if hits != 40 {
		t.Fatalf("every paraphrase should be served from the cache, %d of 40 were", hits)
	}
	time.Sleep(100 * time.Millisecond)
	if after, _ := account(t, e); after != balance {
		t.Fatalf("cache hits must not be charged: %d -> %d", balance, after)
	}
}
