package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/api"
)

// What an agent sends to DeepSeek and gets back, in the shape of its API docs: the thinking switch, reasoning that
// must be sent back together with tool calls, and tools. Only model and stream_options may change on the way there,
// and nothing on the way back. While a request waits, DeepSeek sends keep-alives; here for longer than the gateway's
// limits for the first byte and for silence, which must not end the request.
func TestDeepSeekPassesThrough(t *testing.T) {
	const fields = `"max_tokens":500,"thinking":{"type":"disabled"},"reasoning_effort":"low",
		"tools":[{"type":"function","function":{"name":"search","strict":true,"parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}],
		"messages":[{"role":"user","content":"hi"},
			{"role":"assistant","content":null,"reasoning_content":"look it up","tool_calls":[{"id":"c1","type":"function","function":{"name":"search","arguments":"{\"q\":\"a\"}"}}]},
			{"role":"tool","tool_call_id":"c1","content":"found"}]`
	const usage = `"usage":{"prompt_tokens":1000,"completion_tokens":10,"total_tokens":1010,"prompt_cache_hit_tokens":900,"prompt_cache_miss_tokens":100,"completion_tokens_details":{"reasoning_tokens":4}}`
	const streamReply = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":"hm"},"finish_reason":null}],"usage":null}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c2","type":"function","function":{"name":"search","arguments":""}}]},"finish_reason":null}],"usage":null}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":\"b\"}"}}]},"finish_reason":null}],"usage":null}

data: {"choices":[{"index":0,"delta":{"content":""},"finish_reason":"tool_calls"}],` + usage + `}

data: [DONE]

`
	const plainReply = `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":"hm","tool_calls":[{"id":"c2","type":"function","function":{"name":"search","arguments":"{}"}}]},"finish_reason":"tool_calls"}],` + usage + `}`
	const limit, beats, beat = 200 * time.Millisecond, 12, 50 * time.Millisecond

	for _, c := range []struct{ name, extra, keepAlive, reply string }{
		{"stream", `"stream":true,"stream_options":{"include_usage":true},`, ": keep-alive\n\n", streamReply},
		{"no stream", "", "\n", plainReply},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, do := newEnv(t, setup{billing: true, balance: 10_000_000, header: limit, opt: func(o *api.Options) {
				o.FirstByteTimeout, o.StreamIdleTimeout = limit, limit
			}})
			got := make(chan []byte, 5)
			e.useUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got <- b
				for range beats {
					io.WriteString(w, c.keepAlive)
					w.(http.Flusher).Flush()
					time.Sleep(beat)
				}
				io.WriteString(w, c.reply)
			})
			resp := do("/v1/chat/completions", `{"model":"chat-default",`+c.extra+fields+`}`, nil)
			body := readAll(t, resp)
			if want := strings.Repeat(c.keepAlive, beats) + c.reply; resp.StatusCode != 200 || body != want {
				t.Fatalf("status %d, the reply changed on the way back:\n%s", resp.StatusCode, body)
			}
			if len(got) != 1 {
				t.Fatalf("the provider was called %d times, want once", len(got))
			}
			var sent, received map[string]any
			if err := json.Unmarshal([]byte(`{`+c.extra+fields+`}`), &sent); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(<-got, &received); err != nil {
				t.Fatal(err)
			}
			delete(received, "model") // the real model name replaces the alias
			if !reflect.DeepEqual(sent, received) {
				t.Errorf("the request changed on the way there:\nsent     %v\nreceived %v", sent, received)
			}
			if prompt, completion, _ := lastUsage(t, e); prompt != 1000 || completion != 10 {
				t.Errorf("usage: %d and %d tokens, want 1000 and 10", prompt, completion)
			}
			var ttft int64
			if err := e.db.QueryRow("SELECT ttft_ms FROM usage_events").Scan(&ttft); err != nil {
				t.Fatal(err)
			}
			if ttft < (beats * beat).Milliseconds() {
				t.Errorf("time to first token is %d ms, so a keep-alive was counted as the first token", ttft)
			}
		})
	}
}
