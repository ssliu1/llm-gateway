// Package stream forwards the upstream SSE stream to the client line by line while counting tokens and measuring time to first byte.
package stream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

var (
	// ErrIdle means upstream sent nothing for longer than Limits.Idle. It counts as an upstream failure.
	ErrIdle = errors.New("upstream sent nothing for too long (idle timeout)")
	// ErrMaxDuration means the stream reached the gateway's maximum stream duration (Limits.Ctx's deadline) and was
	// ended by the gateway. It is not the upstream's fault.
	ErrMaxDuration = errors.New("stream reached the maximum duration allowed by the gateway")
)

// Limits bound how long a stream may run. The zero value means no limits (used by tests).
type Limits struct {
	// Idle is the longest gap allowed between two lines from upstream. When it passes, Stop is called (it must
	// cancel the upstream request, which ends the blocked read) and the stream ends with ErrIdle. 0 = no limit.
	Idle time.Duration
	// Stop cancels the upstream request. Required when Idle > 0.
	Stop func()
	// Ctx is the request context that carries the maximum stream duration as its deadline. When the read from
	// upstream fails because that deadline passed, the stream ends with ErrMaxDuration instead of a generic error.
	Ctx context.Context
}

// Stats is the result of one streaming forward.
type Stats struct {
	PromptTokens     int
	CachedTokens     int // part of PromptTokens read from the provider's prompt cache
	CompletionTokens int
	UsageReported    bool          // whether upstream reported usage
	OutputEstimate   int           // completion tokens estimated from the forwarded output, for when upstream reports none
	ErrorEvent       bool          // whether upstream sent an error event inside the stream
	TTFT             time.Duration // from request start to the first line written to the client, keep-alive comments aside
	Done             bool          // whether [DONE] was received (normal end)
	UpstreamErr      error         // upstream failed or disconnected mid-stream
	ClientErr        error         // writing to the client failed (client disconnected)
}

// Capture keeps a copy of the response while forwarding (for idempotent replay); it gives up once the limit is exceeded.
type Capture struct {
	Max       int
	Buf       bytes.Buffer
	Truncated bool
}

func (c *Capture) write(p []byte) {
	if c == nil || c.Truncated {
		return
	}
	if c.Buf.Len()+len(p) > c.Max {
		c.Truncated = true
		c.Buf.Reset()
		return
	}
	c.Buf.Write(p)
}

type chunk struct {
	Error   *json.RawMessage `json:"error"`
	Choices []struct {
		Delta Output `json:"delta"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
}

// Forward reads SSE from src and writes it to w line by line, flushing as it goes.
//
// The caller has already peeked the first byte and written the response headers, so we are "after the first byte":
// errors can no longer trigger a retry or provider switch (the client already got partial content and starting over elsewhere would garble it),
// so we can only send the client an error event and finish.
//
// Backpressure: w.Write blocks when the client reads slowly, so the loop stops reading upstream, the TCP window pushes the pressure back, and memory does not grow without bound.
//
// Time limits (lim): a stream may not stall (Idle) and may not outlive the request's deadline (Ctx). Both matter for
// billing, not only for resources: a reservation is released by the reconciler after a fixed time, so every request
// must be over well before that (see api.Options.StaleAfter).
func Forward(w http.ResponseWriter, src *bufio.Reader, start time.Time, cp *Capture, lim Limits) Stats {
	var st Stats
	fl, _ := w.(http.Flusher)
	var idleFired atomic.Bool
	var idle *time.Timer
	if lim.Idle > 0 && lim.Stop != nil {
		idle = time.AfterFunc(lim.Idle, func() { idleFired.Store(true); lim.Stop() })
		defer idle.Stop()
	}
	sc := bufio.NewScanner(src)
	// The default per-line limit is 64KB; chunks with tool calls etc. can be longer, so raise it to 1MB to avoid ErrTooLong
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	outputChunks, outputBytes := 0, 0
	first := true
	for sc.Scan() {
		// The idle clock only runs while waiting for upstream: it is paused while a line is written to the client, so a
		// slow client (back-pressure) is never mistaken for a stalled provider.
		if idle != nil {
			idle.Stop()
		}
		line := sc.Bytes()
		if first && len(line) > 0 && line[0] != ':' { // DeepSeek sends ": keep-alive" while a request waits
			st.TTFT = time.Since(start)
			first = false
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			payload := bytes.TrimSpace(line[5:])
			if string(payload) == "[DONE]" {
				st.Done = true
			} else {
				// The error is ignored on purpose: a field of an unexpected type is skipped and the rest is still
				// read, so an unusual delta cannot hide the usage. The line is forwarded either way.
				var c chunk
				_ = json.Unmarshal(payload, &c)
				if c.Usage != nil {
					st.PromptTokens = c.Usage.PromptTokens
					st.CachedTokens = c.Usage.CachedPromptTokens()
					st.CompletionTokens = c.Usage.CompletionTokens
					st.UsageReported = true
				}
				if c.Error != nil {
					st.ErrorEvent = true
				}
				for _, ch := range c.Choices { // several with n > 1
					if n := ch.Delta.Bytes(); n > 0 {
						outputChunks++
						outputBytes += n
					}
				}
				// Most providers send one token per chunk, so counting chunks is close; the size covers those that
				// pack more into a chunk. Kept up to date here because the loop can end at any line.
				st.OutputEstimate = max(outputChunks, EstimateTokens(outputBytes))
			}
		}
		out := append(append(make([]byte, 0, len(line)+1), line...), '\n')
		if _, err := w.Write(out); err != nil {
			st.ClientErr = err
			return st
		}
		cp.write(out)
		if len(line) == 0 && fl != nil { // an empty line separates SSE events, so flush here
			fl.Flush()
		}
		if idle != nil {
			idle.Reset(lim.Idle)
		}
	}
	if fl != nil {
		fl.Flush()
	}
	switch err := sc.Err(); {
	case idleFired.Load():
		st.UpstreamErr = ErrIdle
	case err != nil && lim.Ctx != nil && errors.Is(lim.Ctx.Err(), context.DeadlineExceeded):
		st.UpstreamErr = ErrMaxDuration
	case err != nil:
		st.UpstreamErr = err
	case !st.Done:
		st.UpstreamErr = errors.New("upstream disconnected before sending [DONE]")
	}
	if st.UpstreamErr != nil && !errors.Is(st.UpstreamErr, io.EOF) {
		// tell the client the stream ended abnormally (OpenAI-style error event), then close with [DONE]
		typ := "upstream_error"
		if errors.Is(st.UpstreamErr, ErrMaxDuration) {
			typ = "timeout_error"
		}
		msg := fmt.Sprintf("data: {\"error\":{\"message\":%q,\"type\":%q}}\n\ndata: [DONE]\n\n",
			strings.ReplaceAll(st.UpstreamErr.Error(), "\n", " "), typ)
		if _, err := io.WriteString(w, msg); err == nil && fl != nil {
			fl.Flush()
		}
	}
	return st
}
