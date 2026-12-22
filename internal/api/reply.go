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

// replyUsage is what accounting needs from a complete response body.
type replyUsage struct {
	prompt, completion int  // as reported by the provider, 0 if it reported none
	cachedPrompt       int  // part of prompt that the provider read from its prompt cache
	outputEstimate     int  // completion tokens estimated from the text and tool calls in the body
	failed             bool // not an answer although the status was 200: an error object, or not JSON at all
}

// usageOf reads an OpenAI-style (chat, embeddings) or rerank-style response body.
func usageOf(body []byte) replyUsage {
	var b struct {
		Error   *json.RawMessage `json:"error"`
		Usage   stream.Usage     `json:"usage"`
		Choices []struct {
			Message stream.Output `json:"message"`
		} `json:"choices"`
	}
	// A field of an unexpected type is skipped and the rest is still read; only a body that is not JSON is a failure.
	var typeErr *json.UnmarshalTypeError
	if err := json.Unmarshal(body, &b); err != nil && !errors.As(err, &typeErr) {
		return replyUsage{failed: true}
	}
	u := replyUsage{prompt: b.Usage.PromptTokens, completion: b.Usage.CompletionTokens,
		cachedPrompt: b.Usage.CachedPromptTokens(), failed: b.Error != nil}
	if u.prompt == 0 && b.Usage.TotalTokens > u.completion { // rerank only reports total_tokens
		u.prompt = b.Usage.TotalTokens - u.completion
	}
	size := 0
	for _, c := range b.Choices {
		size += c.Message.Bytes()
	}
	u.outputEstimate = stream.EstimateTokens(size)
	return u
}

// replyCached answers from the cache (exact or semantic; the caller sets X-Cache): no upstream call, no charge.
func (h *Handler) replyCached(w http.ResponseWriter, st *reqState, body []byte) {
	st.cached, st.reachedUp = true, true
	u := usageOf(body)
	st.prompt, st.completed = u.prompt, u.completion // not u.cachedPrompt: no provider read anything this time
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
	u := usageOf(up.body)
	st.prompt, st.cachedPrompt, st.completed = u.prompt, u.cachedPrompt, u.completion
	st.estOutput, st.failedReply = u.outputEstimate, u.failed
	st.ttft = time.Since(st.start)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(up.body); err != nil {
		// The client left or stopped reading until the write deadline. The provider's work is still charged, and the
		// idempotency record below lets a retry with the same key get this answer without a second charge.
		st.status = 499
	}
	// A failed reply must not be cached: the same question would get the error for days after the provider recovered.
	if st.cacheKey != "" && !u.failed {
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
	st.prompt, st.cachedPrompt, st.completed = stats.PromptTokens, stats.CachedTokens, stats.CompletionTokens
	st.ttft = stats.TTFT
	st.estOutput = stats.OutputEstimate
	st.failedReply = stats.ErrorEvent && stats.OutputEstimate == 0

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
	}
	if st.idemKey != "" && st.status == http.StatusOK && cp != nil && !cp.Truncated {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "text/event-stream", Body: append([]byte(nil), cp.Buf.Bytes()...)}
	}
}
