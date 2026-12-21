package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// replySSE is an upstream that streams these data payloads and then [DONE].
func replySSE(payloads ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, p := range append(payloads, "[DONE]") {
			io.WriteString(w, "data: "+p+"\n\n")
		}
	}
}

// metricLines returns the lines of /metrics that start with prefix.
func (e *env) metricLines(t *testing.T, prefix string) (lines []string) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.h.Metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, prefix) {
			lines = append(lines, line)
		}
	}
	return lines
}

// Requests that succeeded but whose provider reported no usage used to be almost free: the prompt was only estimated
// for streams that were cut, a stream's completion was counted in chunks, and a non-streaming reply was charged 0.
// Prices: 1 micro per input token, 2 per output token; the input estimate is a quarter of the request size.
func TestMissingUsageIsEstimatedAndCharged(t *testing.T) {
	bigPrompt := strings.Repeat("word ", 4000)
	request := func(prompt, more string) string {
		return `{"model":"chat-default","max_tokens":100` + more + `,"messages":[{"role":"user","content":"` + prompt + `"}]}`
	}
	const toolCall = `"tool_calls":[{"index":0,"function":{"name":"find","arguments":"{\"city\":\"Paris\"}"}}]` // 4 + 16 bytes
	cases := []struct {
		name           string
		request        string
		upstream       http.HandlerFunc
		wantCompletion int
	}{
		{"stream, big prompt", request(bigPrompt, `,"stream":true`), replySSE(`{"choices":[{"delta":{"content":"hi"}}]}`), 1},
		{"stream, one big chunk", request("hi", `,"stream":true`), replySSE(`{"choices":[{"delta":{"content":"` + strings.Repeat("x", 200) + `"}}]}`), 50},
		{"stream, tool call", request("hi", `,"stream":true`), replySSE(`{"choices":[{"delta":{` + toolCall + `}}]}`), 5},
		{"non-stream", request(bigPrompt, ""), replyJSON(`{"choices":[{"message":{"role":"assistant","content":"a long answer"}}]}`), 4},
		{"non-stream, tool call", request("hi", ""), replyJSON(`{"choices":[{"message":{"role":"assistant","content":null,` + toolCall + `}}]}`), 5},
		{"non-stream, two choices", request("hi", `,"n":2`), replyJSON(`{"choices":[{"message":{"content":"12345678"}},{"message":{"content":"12345678"}}]}`), 4},
		{"usage is all zero", request("hi", ""), replyJSON(`{"choices":[{"message":{"content":"12345678"}}],"usage":{"prompt_tokens":0,"completion_tokens":0}}`), 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
			e.useUpstream(t, c.upstream)
			if resp := do("/v1/chat/completions", c.request, nil); resp.StatusCode != 200 {
				t.Fatalf("status %d: %s", resp.StatusCode, readAll(t, resp))
			} else {
				readAll(t, resp)
			}
			prompt, completion, cost := lastUsage(t, e)
			wantPrompt := len(c.request) / 4
			if prompt != wantPrompt || completion != c.wantCompletion || cost != int64(wantPrompt+2*c.wantCompletion) {
				t.Errorf("prompt=%d completion=%d cost=%d, want %d, %d, %d", prompt, completion, cost,
					wantPrompt, c.wantCompletion, wantPrompt+2*c.wantCompletion)
			}
			assertSettled(t, e)
			want := `gw_usage_estimated_total{provider="mock-0",status="200"} 1`
			if got := e.metricLines(t, "gw_usage_estimated_total{"); len(got) != 1 || got[0] != want {
				t.Errorf("metric %q, want %q", got, want)
			}
		})
	}
}

// An estimate can be wrong, so like any charge it never exceeds what was reserved.
func TestEstimatedChargeIsCappedAtTheReservation(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
	e.useUpstream(t, replyJSON(`{"choices":[{"message":{"content":"`+strings.Repeat("x", 4000)+`"}}]}`))
	readAll(t, do("/v1/chat/completions", chatBody, nil)) // max_tokens 5
	if _, _, cost := lastUsage(t, e); cost != int64(len(chatBody)/4+5*2) {
		t.Fatalf("charged %d, want the reservation %d", cost, len(chatBody)/4+5*2)
	}
}

// Only a provider's answer is charged: not an error sent with status 200, not a rejected or failed call.
func TestNothingIsEstimatedWithoutAnAnswer(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			io.WriteString(w, `{"error":{"message":"no"}}`)
		}
	}
	cases := []struct {
		name, request string
		upstream      http.HandlerFunc
		wantStatus    int
	}{
		{"error body with status 200", chatBody, replyJSON(`{"error":{"message":"overloaded"}}`), 200},
		{"not JSON", chatBody, replyJSON(`<html>maintenance</html>`), 200},
		{"error event in a stream", streamBody, replySSE(`{"error":{"message":"overloaded"}}`), 200},
		{"rejected by the provider", chatBody, status(400), 400},
		{"provider down", chatBody, status(503), 502},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
			e.useUpstream(t, c.upstream)
			resp := do("/v1/chat/completions", c.request, nil)
			if body := readAll(t, resp); resp.StatusCode != c.wantStatus {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			if prompt, completion, cost := lastUsage(t, e); prompt != 0 || completion != 0 || cost != 0 {
				t.Errorf("prompt=%d completion=%d cost=%d, want nothing", prompt, completion, cost)
			}
			if balance, frozen := account(t, e); balance != 10_000_000 || frozen != 0 {
				t.Errorf("balance=%d frozen=%d", balance, frozen)
			}
			if got := e.metricLines(t, "gw_usage_estimated_total{"); len(got) != 0 {
				t.Errorf("counted as estimated: %q", got)
			}
		})
	}
}

// A cached answer and an idempotent replay of a reply without usage stay free: only the first request is charged.
func TestCacheHitAndReplayWithoutUsageAreFree(t *testing.T) {
	const deterministic = `{"model":"chat-default","temperature":0,"max_tokens":50,"messages":[{"role":"user","content":"hello"}]}`
	for name, c := range map[string]struct {
		body, header, value string
		hdr                 map[string]string
		wantRows            int // a cache hit is recorded in the usage (at no cost), a replay is not
	}{
		"cache hit": {deterministic, "X-Cache", "HIT", nil, 2},
		"replay":    {chatBody, "Idempotent-Replayed", "true", map[string]string{"Idempotency-Key": "k"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e, do := newEnv(t, setup{billing: true, balance: 10_000_000, idem: true})
			e.useUpstream(t, replyJSON(`{"choices":[{"message":{"content":"an answer"}}]}`))
			readAll(t, do("/v1/chat/completions", c.body, c.hdr))
			// The wrap-up writes the cache and the idempotency record before the usage row, so they are there too now.
			_, _, cost := lastUsage(t, e)
			if cost == 0 {
				t.Fatal("the first request should be charged by estimate")
			}
			resp := do("/v1/chat/completions", c.body, c.hdr)
			readAll(t, resp)
			if resp.Header.Get(c.header) != c.value {
				t.Fatalf("second request was not a %s: %v", name, resp.Header)
			}
			if n := usageCount("", c.wantRows); n != c.wantRows {
				t.Fatalf("%d usage rows, want %d", n, c.wantRows)
			}
			if balance, frozen := account(t, e); balance != 10_000_000-cost || frozen != 0 {
				t.Fatalf("balance=%d frozen=%d, want only the first charge of %d", balance, frozen, cost)
			}
		})
	}
}
