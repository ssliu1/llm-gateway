package api_test

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

// A provider can answer 200 with an error, or with something that is not JSON, and be fine again a moment later.
// The bad reply used to be cached for 7 days and replayed for 24 hours.
func TestFailedReplyIsNotStored(t *testing.T) {
	const (
		question   = `{"model":"chat-default","messages":[{"role":"user","content":"hi"}],"max_tokens":5}`
		cacheable  = `{"model":"chat-default","temperature":0,"messages":[{"role":"user","content":"hi"}],"max_tokens":5}`
		streamed   = `{"model":"chat-default","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":5}`
		embeddings = `{"model":"embed-default","input":"hi"}`

		errorBody    = `{"error":{"message":"overloaded"}}`
		html         = `<html>please log in</html>`
		errorEvent   = "data: {\"error\":{\"message\":\"overloaded\"}}\n\ndata: [DONE]\n\n"
		chargedError = `{"error":{"message":"overloaded"},"usage":{"prompt_tokens":3,"completion_tokens":2}}`

		good       = `{"choices":[{"message":{"content":"fine"}}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`
		goodStream = "data: {\"choices\":[{\"delta\":{\"content\":\"fine\"}}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"
		goodVector = `{"data":[{"embedding":[1,0]}],"usage":{"prompt_tokens":3}}`
	)
	const chat, embed = "/v1/chat/completions", "/v1/embeddings"
	key := map[string]string{"Idempotency-Key": "k1"}

	for _, tc := range []struct {
		name, path, body string
		hdr              map[string]string
		first, then      string // what the provider answers the first time and after that
		wantCalls        int32  // provider calls after asking twice
	}{
		{"cache, error object", chat, cacheable, nil, errorBody, good, 2},
		{"cache, not JSON", chat, cacheable, nil, html, good, 2},
		{"cache, error object with usage", chat, cacheable, nil, chargedError, good, 2},
		{"cache, embeddings", embed, embeddings, nil, errorBody, goodVector, 2},
		{"replay, error object", chat, question, key, errorBody, good, 2},
		{"replay, not JSON", chat, question, key, html, good, 2},
		{"replay, error in a stream", chat, streamed, key, errorEvent, goodStream, 2},
		// This one cost money, so asking again with the same key must not cost it twice.
		{"replay, error object with usage", chat, question, key, chargedError, good, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, do := newEnv(t, setup{billing: true, idem: true, balance: 1_000_000})
			var calls atomic.Int32
			e.useUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					io.WriteString(w, tc.first)
				} else {
					io.WriteString(w, tc.then)
				}
			})
			want := []string{tc.first, tc.then}
			if tc.wantCalls == 1 {
				want[1] = tc.first
			}
			for i, w := range want {
				resp := do(tc.path, tc.body, tc.hdr)
				if got := readAll(t, resp); resp.StatusCode != 200 || got != w {
					t.Fatalf("answer %d: %d %q, want 200 %q", i+1, resp.StatusCode, got, w)
				}
			}
			if calls.Load() != tc.wantCalls {
				t.Errorf("provider calls: %d, want %d", calls.Load(), tc.wantCalls)
			}
		})
	}
}
