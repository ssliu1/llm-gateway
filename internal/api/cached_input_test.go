package api_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// setCachedPrice gives cached input a price of its own: 0.02 micros per token, 50 times cheaper than normal input.
func (e *env) setCachedPrice(t *testing.T) {
	t.Helper()
	if _, err := e.db.Exec("UPDATE prices SET cached_input_per_mtok_micros = input_per_mtok_micros / 50"); err != nil {
		t.Fatal(err)
	}
	e.reloadConfig(t)
}

// Input that the provider read from its prompt cache is charged at the cached price, whatever the provider calls the
// count. The usage row, the ledger and the hourly rollup must agree. Prices: 1 micro per input token, 2 per output.
func TestCachedInputIsChargedAtItsOwnPrice(t *testing.T) {
	const full, cheap = 1000 + 10*2, 100 + 18 + 10*2 // 900 of the 1000 prompt tokens cached: 900 * 0.02 = 18
	usage := func(more string) string {
		return `{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":10,"total_tokens":1010` + more + `}}`
	}
	const openAI, deepSeek = `,"prompt_tokens_details":{"cached_tokens":900}`, `,"prompt_cache_hit_tokens":900,"prompt_cache_miss_tokens":100`
	cases := []struct {
		name       string
		upstream   http.HandlerFunc
		noPrice    bool // the price row has no cached price
		wantCached int
		wantCost   int64
	}{
		{"OpenAI", replyJSON(usage(openAI)), false, 900, cheap},
		{"DeepSeek", replyJSON(usage(deepSeek)), false, 900, cheap},
		{"both names", replyJSON(usage(openAI + deepSeek)), false, 900, cheap},
		{"stream", replySSE(`{"choices":[{"delta":{"content":"hi"}}]}`, usage(openAI)), false, 900, cheap},
		{"stream, DeepSeek", replySSE(`{"choices":[{"delta":{"content":"hi"}}]}`, usage(deepSeek)), false, 900, cheap},
		{"no cached price", replyJSON(usage(openAI)), true, 900, full},
		{"not reported", replyJSON(usage("")), false, 0, full},
		{"null", replyJSON(usage(`,"prompt_tokens_details":null`)), false, 0, full},
		{"negative", replyJSON(usage(`,"prompt_tokens_details":{"cached_tokens":-900}`)), false, 0, full},
		{"more than the prompt", replyJSON(usage(`,"prompt_tokens_details":{"cached_tokens":1001}`)), false, 0, full},
		{"wrong type", replyJSON(usage(`,"prompt_tokens_details":{"cached_tokens":"900"}`)), false, 0, full},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
			if !c.noPrice {
				e.setCachedPrice(t)
			}
			e.useUpstream(t, c.upstream)
			stream := ""
			if strings.HasPrefix(c.name, "stream") {
				stream = `,"stream":true`
			}
			resp := do("/v1/chat/completions", `{"model":"chat-default","max_tokens":2000`+stream+`,"messages":[{"role":"user","content":"hi"}]}`, nil)
			if body := readAll(t, resp); resp.StatusCode != 200 {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			prompt, completion, cost := lastUsage(t, e)
			var cached int
			var charged int64
			e.db.QueryRow("SELECT cached_prompt_tokens FROM usage_events").Scan(&cached)
			e.db.QueryRow("SELECT amount_micros FROM balance_txns WHERE type = 'settle'").Scan(&charged)
			if prompt != 1000 || completion != 10 || cached != c.wantCached {
				t.Errorf("prompt=%d cached=%d completion=%d, want 1000, %d, 10", prompt, cached, completion, c.wantCached)
			}
			if cost != c.wantCost || charged != c.wantCost {
				t.Errorf("usage row says %d, ledger says %d, want %d", cost, charged, c.wantCost)
			}
			assertSettled(t, e)
		})
	}
}

// How much will be cached is not known before the call, so the reservation assumes none of it is.
func TestReservationAssumesNothingIsCached(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 500})
	e.setCachedPrice(t)
	body := `{"model":"chat-default","max_tokens":1,"messages":[{"role":"user","content":"` + strings.Repeat("word ", 800) + `"}]}`
	resp := do("/v1/chat/completions", body, nil) // about 1000 input tokens: 1000 micros, or 20 if all were cached
	if got := readAll(t, resp); resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402: %s", resp.StatusCode, got)
	}
}

// An answer from the gateway's own response cache repeats the usage of the first answer, but no provider read anything.
func TestResponseCacheHitCountsNoCachedInput(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
	e.setCachedPrice(t)
	e.useUpstream(t, replyJSON(`{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":900}}}`))
	body := `{"model":"chat-default","max_tokens":2000,"temperature":0,"messages":[{"role":"user","content":"hi"}]}`
	readAll(t, do("/v1/chat/completions", body, nil))
	waitForUsage(t, e, 5*time.Second)
	resp := do("/v1/chat/completions", body, nil)
	readAll(t, resp)
	if resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("X-Cache = %q, want HIT", resp.Header.Get("X-Cache"))
	}
	var n, cachedInput int
	var cost int64
	for deadline := time.Now().Add(5 * time.Second); n == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		e.db.QueryRow("SELECT COUNT(*), COALESCE(SUM(cached_prompt_tokens), 0), COALESCE(SUM(cost_micros), 0) FROM usage_events WHERE cached = 1").
			Scan(&n, &cachedInput, &cost)
	}
	if n != 1 || cachedInput != 0 || cost != 0 {
		t.Fatalf("rows=%d cached input=%d cost=%d, want 1, 0, 0", n, cachedInput, cost)
	}
}

// Anthropic reports the parts of the prompt separately. All of them must be billed, each once: 100 new tokens and 50
// written to the cache at the input price (3), 850 read from it at the cached price (0.06), 10 output tokens at 15.
func TestAnthropicCachedInputIsBilledOnce(t *testing.T) {
	const input = `"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":850`
	reply := func(w http.ResponseWriter, r *http.Request) {
		if req, _ := io.ReadAll(r.Body); !strings.Contains(string(req), `"stream":true`) {
			replyJSON(`{"id":"msg_1","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{`+input+`,"output_tokens":10}}`)(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"message_start","message":{"id":"msg_1","usage":{`+input+`,"output_tokens":1}}}`+"\n\n"+
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`+"\n\n"+
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}`+"\n\n"+
			`data: {"type":"message_stop"}`+"\n\n")
	}
	for _, stream := range []string{"false", "true"} {
		t.Run("stream="+stream, func(t *testing.T) {
			e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
			e.addAnthropicProvider(t)
			e.setCachedPrice(t)
			e.useUpstream(t, reply)
			e.db.Exec("UPDATE providers a JOIN providers b ON b.id = 1 SET a.base_url = b.base_url WHERE a.name = 'claude-mock'")
			e.reloadConfig(t)
			resp := do("/v1/chat/completions", `{"model":"claude-default","max_tokens":2000,"stream":`+stream+`,"messages":[{"role":"user","content":"hi"}]}`, nil)
			body := readAll(t, resp)
			if resp.StatusCode != 200 || !strings.Contains(body, `"prompt_tokens":1000`) || !strings.Contains(body, `"cached_tokens":850`) {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			prompt, completion, cost := lastUsage(t, e)
			if want := int64(150*3 + 51 + 10*15); prompt != 1000 || completion != 10 || cost != want {
				t.Errorf("prompt=%d completion=%d cost=%d, want 1000, 10, %d", prompt, completion, cost, want)
			}
			assertSettled(t, e)
		})
	}
}
