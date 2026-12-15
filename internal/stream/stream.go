// Package stream forwards the upstream SSE stream to the client line by line while counting tokens and measuring time to first byte.
package stream

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Stats is the result of one streaming forward.
type Stats struct {
	PromptTokens     int
	CompletionTokens int
	UsageReported    bool          // whether upstream reported usage; if not, CompletionTokens is estimated from the chunk count
	TTFT             time.Duration // from request start to the first line written to the client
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
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// Forward reads SSE from src and writes it to w line by line, flushing as it goes.
//
// The caller has already peeked the first byte and written the response headers, so we are "after the first byte":
// errors can no longer trigger a retry or provider switch (the client already got partial content and starting over elsewhere would garble it),
// so we can only send the client an error event and finish.
//
// Backpressure: w.Write blocks when the client reads slowly, so the loop stops reading upstream, the TCP window pushes the pressure back, and memory does not grow without bound.
func Forward(w http.ResponseWriter, src *bufio.Reader, start time.Time, cp *Capture) Stats {
	var st Stats
	fl, _ := w.(http.Flusher)
	sc := bufio.NewScanner(src)
	// The default per-line limit is 64KB; chunks with tool calls etc. can be longer, so raise it to 1MB to avoid ErrTooLong
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	contentChunks := 0
	first := true
	for sc.Scan() {
		line := sc.Bytes()
		if first {
			st.TTFT = time.Since(start)
			first = false
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			payload := bytes.TrimSpace(line[5:])
			if string(payload) == "[DONE]" {
				st.Done = true
			} else {
				var c chunk
				if json.Unmarshal(payload, &c) == nil {
					if c.Usage != nil {
						st.PromptTokens = c.Usage.PromptTokens
						st.CompletionTokens = c.Usage.CompletionTokens
						st.UsageReported = true
					}
					if len(c.Choices) > 0 && c.Choices[0].Delta.Content != "" {
						contentChunks++
					}
				}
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
	}
	if fl != nil {
		fl.Flush()
	}
	if err := sc.Err(); err != nil {
		st.UpstreamErr = err
	} else if !st.Done {
		st.UpstreamErr = errors.New("upstream disconnected before sending [DONE]")
	}
	if !st.UsageReported {
		st.CompletionTokens = contentChunks // rough estimate when upstream gives no usage: about one token per content chunk
	}
	if st.UpstreamErr != nil && !errors.Is(st.UpstreamErr, io.EOF) {
		// tell the client the stream ended abnormally (OpenAI-style error event), then close with [DONE]
		msg := fmt.Sprintf("data: {\"error\":{\"message\":%q,\"type\":\"upstream_error\"}}\n\ndata: [DONE]\n\n",
			strings.ReplaceAll(st.UpstreamErr.Error(), "\n", " "))
		if _, err := io.WriteString(w, msg); err == nil && fl != nil {
			fl.Flush()
		}
	}
	return st
}
