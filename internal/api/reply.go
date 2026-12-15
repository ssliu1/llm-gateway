package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/ssliu1/llm-gateway/internal/idempotency"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/stream"
)

// cacheable says whether a request may be served from / written to the exact-match cache:
// every embeddings request (same text, same vector), and non-streaming chat requests with temperature explicitly 0
// (deterministic enough that replaying the previous answer is what the caller asked for).
func cacheable(ep endpoint, body providers.ChatBody, isStream bool) bool {
	switch ep.kind {
	case "embeddings":
		return true
	case "chat":
		raw, ok := body["temperature"]
		if !ok || isStream {
			return false
		}
		var t float64
		return json.Unmarshal(raw, &t) == nil && t == 0
	}
	return false
}

// usageOf extracts token usage from an OpenAI-style (chat, embeddings) or rerank-style response body.
func usageOf(body []byte) (prompt, completion int) {
	var u struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &u) != nil {
		return 0, 0
	}
	prompt, completion = u.Usage.PromptTokens, u.Usage.CompletionTokens
	if prompt == 0 && u.Usage.TotalTokens > completion { // rerank only reports total_tokens
		prompt = u.Usage.TotalTokens - completion
	}
	return prompt, completion
}

// replyCached answers from the cache: no upstream call, no charge.
func (h *Handler) replyCached(w http.ResponseWriter, st *reqState, body []byte) {
	st.cached, st.reachedUp = true, true
	st.prompt, st.completed = usageOf(body)
	st.ttft = time.Since(st.start)
	h.Metrics.CacheHits.Inc()
	w.Header().Set("X-Cache", "HIT")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
	if st.idemKey != "" {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "application/json", Body: body}
	}
}

// replyNonStream writes the fully read upstream response to the client.
func (h *Handler) replyNonStream(w http.ResponseWriter, st *reqState, up *upstreamOK) {
	st.prompt, st.completed = usageOf(up.body)
	st.ttft = time.Since(st.start)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(up.body)
	if st.cacheKey != "" {
		st.cacheBody = up.body
	}
	if st.idemKey != "" {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "application/json", Body: up.body}
	}
}

// replyStream forwards the whole stream after the first byte has arrived.
func (h *Handler) replyStream(w http.ResponseWriter, ctx context.Context, st *reqState, up *upstreamOK) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // tell Nginx not to buffer SSE
	w.WriteHeader(http.StatusOK)

	var cp *stream.Capture
	if st.idemKey != "" {
		cp = &stream.Capture{Max: h.Opt.IdemCaptureMax}
	}
	stats := stream.Forward(w, up.reader, st.start, cp)
	st.prompt, st.completed, st.ttft = stats.PromptTokens, stats.CompletionTokens, stats.TTFT

	switch {
	case stats.ClientErr != nil || ctx.Err() != nil:
		st.status = 499
	case stats.UpstreamErr != nil:
		// upstream failed after the first byte: no retry; record one failure and log the real status
		st.status = http.StatusBadGateway
		up.br.Record(false)
		h.setBreakerGauge(up.prov, up.br)
	}
	if st.idemKey != "" && st.status == http.StatusOK && cp != nil && !cp.Truncated {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "text/event-stream", Body: append([]byte(nil), cp.Buf.Bytes()...)}
	}
}
