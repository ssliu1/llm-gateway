package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/api"
)

const claudeBody = `{"model":"claude-default","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"}],"max_tokens":4}`

// An OpenAI-format client talks to an Anthropic upstream through the gateway (non-streaming).
func TestAnthropicNonStream(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000})
	e.addAnthropicProvider(t)
	resp := do("/v1/chat/completions", claudeBody, nil)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "claude-mock" {
		t.Fatalf("status=%d provider=%s body=%s", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), body)
	}
	// OpenAI shape, stop reason mapped (the mock cut the answer at max_tokens=4 -> "length"), usage converted
	for _, want := range []string{`"object":"chat.completion"`, `"finish_reason":"length"`, `"completion_tokens":4`, `"role":"assistant"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in %s", want, body)
		}
	}
	waitForUsage(t, e, 5*time.Second)
	var completion int
	var cost int64
	e.db.QueryRow("SELECT completion_tokens, cost_micros FROM usage_events WHERE model_alias='claude-default'").Scan(&completion, &cost)
	if completion != 4 || cost == 0 {
		t.Fatalf("usage not recorded from the converted response: completion=%d cost=%d", completion, cost)
	}
}

// Streaming: Anthropic events come out as OpenAI chunks with a final usage chunk and [DONE].
func TestAnthropicStream(t *testing.T) {
	e, do := newEnv(t, setup{})
	e.addAnthropicProvider(t)
	resp := do("/v1/chat/completions", strings.Replace(claudeBody, `"max_tokens":4`, `"max_tokens":4,"stream":true`, 1), nil)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status=%d ct=%s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	for _, want := range []string{`"object":"chat.completion.chunk"`, `"content":"this"`, `"finish_reason":"length"`, `"completion_tokens":4`, "data: [DONE]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in %s", want, body)
		}
	}
	if n := usageCount("WHERE model_alias='claude-default' AND completion_tokens=4 AND status=200", 1); n != 1 {
		t.Fatalf("stream usage rows=%d", n)
	}
}

// The client sent no max_tokens, which Anthropic requires (the mock rejects the request without it): the gateway sends
// its default, set to 3 here, so the answer is cut there and the client sees finish_reason "length".
func TestAnthropicDefaultMaxTokensFilledIn(t *testing.T) {
	e, do := newEnv(t, setup{opt: func(o *api.Options) { o.DefaultMaxTokens = 3 }})
	e.addAnthropicProvider(t)
	resp := do("/v1/chat/completions", `{"model":"claude-default","messages":[{"role":"user","content":"hello"}]}`, nil)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, `"completion_tokens":3`) || !strings.Contains(body, `"finish_reason":"length"`) {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
}

// Requests that cannot be put into the Anthropic format are the caller's mistake. They used to count as failures of
// the provider: each was tried three times, so four of them opened its breaker, and every other caller of the model got
// an error for 30 seconds.
func TestUnsendableRequestsDoNotBlockTheProvider(t *testing.T) {
	const balance = 1_000_000
	e, do := newEnv(t, setup{billing: true, balance: balance})
	mock := e.addAnthropicProvider(t)
	// Room for one of these requests at a time: a token reservation that is not given back makes the next one a 429.
	if _, err := e.db.Exec("UPDATE api_keys SET tpm = 1500"); err != nil {
		t.Fatal(err)
	}
	e.reloadConfig(t)

	for _, tc := range []struct{ path, body, code string }{
		{"/v1/embeddings", `{"model":"claude-default","input":"hello"}`, "endpoint_not_supported"},
		{"/v1/rerank", `{"model":"claude-default","query":"q","documents":["a","b"]}`, "endpoint_not_supported"},
		{"/v1/chat/completions", `{"model":"claude-default","max_tokens":1000,"messages":"oops"}`, "invalid_request_format"},
		{"/v1/chat/completions", `{"model":"claude-default","max_tokens":1000,"stream":true,"messages":"oops"}`, "invalid_request_format"},
		{"/v1/chat/completions", `{"model":"claude-default","max_tokens":1000,"messages":[{"role":"user","content":"hi"}],"tools":"oops"}`, "invalid_request_format"},
	} {
		for range 12 { // the breaker judges after 10 calls
			resp := do(tc.path, tc.body, nil)
			body := readAll(t, resp)
			if resp.StatusCode != 400 || !strings.Contains(body, `"code":"`+tc.code+`"`) || !strings.Contains(body, `"type":"invalid_request_error"`) {
				t.Fatalf("%s %s: want 400 %s, got %d %s", tc.path, tc.body, tc.code, resp.StatusCode, body)
			}
		}
	}
	if n := mock.Requests(); n != 0 {
		t.Errorf("the provider got %d requests, want none", n)
	}
	acc, err := e.bill.Get(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if acc.Balance != balance || acc.Frozen != 0 {
		t.Errorf("reservations were not given back: %+v", acc)
	}
	resp := do("/v1/chat/completions", claudeBody, nil)
	if body := readAll(t, resp); resp.StatusCode != 200 {
		t.Fatalf("a normal request must still work, got %d %s", resp.StatusCode, body)
	}
}
