package api_test

import (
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
	time.Sleep(100 * time.Millisecond)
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

// A request that cannot be converted to the Anthropic format fails with an OpenAI-style error instead of crashing.
func TestAnthropicUnconvertibleRequestFailsCleanly(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 1_000_000})
	e.addAnthropicProvider(t)
	// a system role message that survives conversion would make the mock answer 400; use an invalid body instead:
	resp := do("/v1/chat/completions", `{"model":"claude-default","messages":"oops"}`, nil)
	body := readAll(t, resp)
	if resp.StatusCode != 502 && resp.StatusCode != 400 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"error"`) {
		t.Fatalf("expected an OpenAI-style error body: %s", body)
	}
}
