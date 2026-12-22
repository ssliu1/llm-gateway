package api_test

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

const embedBody = `{"model":"embed-default","input":"hello embedding world"}`
const rerankBody = `{"model":"rerank-default","query":"q","documents":["a","bb","ccc"],"top_n":2}`

func account(t *testing.T, e *env) (balance, frozen int64) {
	t.Helper()
	a, err := e.bill.Get(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return a.Balance, a.Frozen
}

// A normal chat call is charged by actual tokens and the unused part of the reservation is returned.
func TestChatChargesActualCost(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
	resp := do("/v1/chat/completions", chatBody, nil)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Balance-Remaining-Micros") == "" {
		t.Fatalf("status=%d headers=%v body=%s", resp.StatusCode, resp.Header, body)
	}
	waitForUsage(t, e, 5*time.Second)
	// mock usage for chatBody: prompt = len(message)/4+1 tokens, 5 completion tokens; price in=1.0, out=2.0 per token (micros)
	var prompt, completion int
	var cost int64
	if err := e.db.QueryRow("SELECT prompt_tokens, completion_tokens, cost_micros FROM usage_events").Scan(&prompt, &completion, &cost); err != nil {
		t.Fatal(err)
	}
	want := int64(prompt)*1 + int64(completion)*2
	if cost != want || completion != 5 {
		t.Fatalf("cost=%d want %d (prompt=%d completion=%d)", cost, want, prompt, completion)
	}
	balance, frozen := account(t, e)
	if balance != 10_000_000-cost || frozen != 0 {
		t.Fatalf("balance=%d frozen=%d cost=%d", balance, frozen, cost)
	}
}

// The balance only covers 5 reservations; 100 concurrent requests -> exactly 5 succeed, the rest get 402,
// and the balance never goes negative.
func TestConcurrentRequestsCannotOverspendBalance(t *testing.T) {
	e, do := newEnv(t, setup{billing: true})
	// worst case of chatBody: est input tokens + max_tokens(5), at in=1, out=2 micros per token
	est := int64(len(chatBody) / 4)
	freeze := est*1 + 5*2
	if err := e.bill.TopUp(t.Context(), 1, 5*freeze, "five"); err != nil {
		t.Fatal(err)
	}
	e.reloadConfig(t)
	// Slow the upstream down so that all 100 reservations happen before the first settlement refunds anything.
	e.mocks[0].SetFaults(mockprovider.Faults{FirstTokenDelayMs: 800})

	var ok, paymentRequired, other int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := do("/v1/chat/completions", chatBody, nil)
			readAll(t, resp)
			switch resp.StatusCode {
			case 200:
				atomic.AddInt64(&ok, 1)
			case 402:
				atomic.AddInt64(&paymentRequired, 1)
			default:
				atomic.AddInt64(&other, 1)
			}
		}()
	}
	wg.Wait()
	if ok != 5 || paymentRequired != 95 || other != 0 {
		t.Fatalf("ok=%d 402=%d other=%d", ok, paymentRequired, other)
	}
	time.Sleep(200 * time.Millisecond)
	balance, frozen := account(t, e)
	if balance < 0 || frozen != 0 {
		t.Fatalf("balance=%d frozen=%d", balance, frozen)
	}
}

// An upstream failure must give the whole reservation back.
func TestFailedRequestReleasesReservation(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	if r := do("/v1/chat/completions", chatBody, nil); r.StatusCode != 502 {
		t.Fatalf("status=%d", r.StatusCode)
	}
	time.Sleep(100 * time.Millisecond)
	if balance, frozen := account(t, e); balance != 5_000_000 || frozen != 0 {
		t.Fatalf("balance=%d frozen=%d", balance, frozen)
	}
}

// Client disconnects mid-stream: tokens produced so far are still charged and nothing stays frozen.
func TestClientDisconnectStillSettles(t *testing.T) {
	e, _ := newEnv(t, setup{billing: true, balance: 5_000_000})
	e.mocks[0].SetFaults(mockprovider.Faults{TokensPerSec: 5})
	cancelAfterFirstLine(t, e, streamBody)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, frozen := account(t, e); frozen == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reservation stayed frozen after the client disconnected")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBudgetRejectsAfterLimit(t *testing.T) {
	// The worst case of chatBody (its input and 5 output tokens at 2 micros) fits once, but not a second time.
	worst := int64(len(chatBody)/4 + 5*2)
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000, dailyBudget: worst})
	if r := do("/v1/chat/completions", chatBody, nil); r.StatusCode != 200 {
		t.Fatalf("first request should pass, got %d: %s", r.StatusCode, readAll(t, r))
	}
	assertNothingHeld(t, e)
	r := do("/v1/chat/completions", chatBody, nil)
	body := readAll(t, r)
	if r.StatusCode != 429 || !strings.Contains(body, "budget_daily_exceeded") {
		t.Fatalf("status=%d body=%s", r.StatusCode, body)
	}
}

func TestEmbeddingsCacheHitIsFree(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000})
	first := do("/v1/embeddings", embedBody, nil)
	b1 := readAll(t, first)
	if first.StatusCode != 200 || first.Header.Get("X-Cache") != "" || !strings.Contains(b1, `"embedding"`) {
		t.Fatalf("status=%d headers=%v body=%s", first.StatusCode, first.Header, b1)
	}
	waitForUsage(t, e, 5*time.Second) // the wrap-up writes the usage row after the cache
	balanceAfterFirst, _ := account(t, e)

	second := do("/v1/embeddings", embedBody, nil)
	b2 := readAll(t, second)
	if second.StatusCode != 200 || second.Header.Get("X-Cache") != "HIT" || b2 != b1 {
		t.Fatalf("second should be a cache hit with the same body: %d %v", second.StatusCode, second.Header)
	}
	if e.mocks[0].Requests() != 1 {
		t.Fatalf("upstream calls=%d, want 1", e.mocks[0].Requests())
	}
	if n := usageCount("WHERE cached = 1", 1); n != 1 {
		t.Fatalf("expected one cached usage row, got %d", n)
	}
	if balance, _ := account(t, e); balance != balanceAfterFirst {
		t.Fatalf("a cache hit must not be charged: %d -> %d", balanceAfterFirst, balance)
	}
	var cachedCost int64
	if err := e.db.QueryRow("SELECT cost_micros FROM usage_events WHERE cached = 1").Scan(&cachedCost); err != nil || cachedCost != 0 {
		t.Fatalf("the cached usage row must have cost 0, got %d (err %v)", cachedCost, err)
	}
}

func TestRerank(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000})
	resp := do("/v1/rerank", rerankBody, nil)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "relevance_score") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	waitForUsage(t, e, 5*time.Second)
	var prompt int
	var cost int64
	e.db.QueryRow("SELECT prompt_tokens, cost_micros FROM usage_events").Scan(&prompt, &cost)
	if prompt == 0 || cost == 0 {
		t.Fatalf("rerank usage not recorded: prompt=%d cost=%d", prompt, cost)
	}
	_ = fmt.Sprint
}

func TestChatCacheOnlyForTemperatureZero(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000})
	zero := `{"model":"chat-default","temperature":0,"messages":[{"role":"user","content":"hello"}],"max_tokens":5}`
	warm := `{"model":"chat-default","temperature":0.7,"messages":[{"role":"user","content":"hello"}],"max_tokens":5}`

	// temperature 0: the second identical request is a free cache hit
	readAll(t, do("/v1/chat/completions", zero, nil))
	time.Sleep(100 * time.Millisecond)
	resp := do("/v1/chat/completions", zero, nil)
	readAll(t, resp)
	if resp.Header.Get("X-Cache") != "HIT" || e.mocks[0].Requests() != 1 {
		t.Fatalf("temperature 0 should be cached: header=%q upstream=%d", resp.Header.Get("X-Cache"), e.mocks[0].Requests())
	}
	// temperature > 0, no temperature, and streaming are never cached
	for _, b := range []string{warm, chatBody, strings.Replace(zero, `"temperature":0,`, `"temperature":0,"stream":true,`, 1)} {
		before := e.mocks[0].Requests()
		readAll(t, do("/v1/chat/completions", b, nil))
		time.Sleep(50 * time.Millisecond)
		r := do("/v1/chat/completions", b, nil)
		readAll(t, r)
		if r.Header.Get("X-Cache") == "HIT" || e.mocks[0].Requests() != before+2 {
			t.Fatalf("must not be cached: %s", b)
		}
	}
}
