package api

import (
	"context"
	"encoding/json"
	"errors"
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

// replyCached answers from the cache (exact or semantic; the caller sets X-Cache): no upstream call, no charge.
func (h *Handler) replyCached(w http.ResponseWriter, st *reqState, body []byte) {
	st.cached, st.reachedUp = true, true
	st.prompt, st.completed = usageOf(body)
	st.ttft = time.Since(st.start)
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
	if _, err := w.Write(up.body); err != nil {
		// The client left or stopped reading until the write deadline. The provider's work is still charged, and the
		// idempotency record below lets a retry with the same key get this answer without a second charge.
		st.status = 499
	}
	if st.cacheKey != "" {
		st.cacheBody = up.body
	}
	if st.idemKey != "" {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "application/json", Body: up.body}
	}
}

// replyStream forwards the whole stream after the first byte has arrived.
//
// clientCtx is the client's request context; ctx is the request context that also carries the maximum stream
// duration. They tell apart the three ways a stream can end early: the client left (499, says nothing about the
// provider), the gateway's maximum duration passed (504, not the provider's fault either), or the provider failed or
// went idle (502, counted by the breaker).
func (h *Handler) replyStream(w http.ResponseWriter, clientCtx, ctx context.Context, st *reqState, up *upstreamOK) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // tell Nginx not to buffer SSE
	w.WriteHeader(http.StatusOK)

	var cp *stream.Capture
	if st.idemKey != "" {
		cp = &stream.Capture{Max: h.Opt.IdemCaptureMax}
	}
	stats := stream.Forward(w, up.reader, st.start, cp, stream.Limits{Idle: h.Opt.StreamIdleTimeout, Stop: up.cancel, Ctx: ctx})
	st.prompt, st.completed, st.ttft = stats.PromptTokens, stats.CompletionTokens, stats.TTFT

	switch {
	case stats.ClientErr != nil || clientCtx.Err() != nil:
		st.status = 499
	case errors.Is(stats.UpstreamErr, stream.ErrMaxDuration):
		st.status, st.errCode = http.StatusGatewayTimeout, "stream_max_duration"
	case stats.UpstreamErr != nil:
		// upstream failed or went idle after the first byte: no retry; record one failure and log the real status
		st.status = http.StatusBadGateway
		if errors.Is(stats.UpstreamErr, stream.ErrIdle) {
			st.errCode = "upstream_idle_timeout"
		}
		up.br.Record(false)
		h.setBreakerGauge(up.prov, up.br)
	}
	if st.idemKey != "" && st.status == http.StatusOK && cp != nil && !cp.Truncated {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "text/event-stream", Body: append([]byte(nil), cp.Buf.Bytes()...)}
	}
}
