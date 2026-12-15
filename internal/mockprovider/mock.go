// Package mockprovider simulates an LLM provider (OpenAI-compatible API) for tests, load tests and fault drills.
// All tests and load tests use only this; no paid real API is ever called.
package mockprovider

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Faults are the fault parameters that can be changed at runtime via POST /admin/faults.
type Faults struct {
	FirstTokenDelayMs int     `json:"first_token_delay_ms"` // delay before the first token
	TokensPerSec      float64 `json:"tokens_per_sec"`       // output speed; 0 means unthrottled (as fast as possible)
	ErrorRate         float64 `json:"error_rate"`           // 0-1, probability of returning ErrorStatus
	ErrorStatus       int     `json:"error_status"`         // defaults to 500
	Down              bool    `json:"down"`                 // outage: every request gets 503 immediately
	Hang              bool    `json:"hang"`                 // timeout: accept the request and never respond until the client gives up
	BreakStreamAfter  int     `json:"break_stream_after"`   // >0: drop the connection after N streamed chunks, simulating a failure after the first byte
}

// Server is the mock provider.
type Server struct {
	mu     sync.RWMutex
	faults Faults

	reqMu    sync.Mutex
	requests int64        // total chat requests received; tests use it to assert how many times upstream was called
	active   atomic.Int64 // requests currently in flight; tests use it to assert upstream was cancelled after the client disconnected
}

func New() *Server { return &Server{} }

// Active returns the number of chat requests currently in flight.
func (s *Server) Active() int64 { return s.active.Load() }

// Requests returns the number of chat-type requests received so far.
func (s *Server) Requests() int64 {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	return s.requests
}

func (s *Server) SetFaults(f Faults) {
	s.mu.Lock()
	s.faults = f
	s.mu.Unlock()
}

func (s *Server) getFaults() Faults {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.faults
}

// Handler returns the full router.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	mux.HandleFunc("POST /admin/faults", s.setFaults)
	mux.HandleFunc("GET /admin/faults", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, s.getFaults())
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		// the health check is also affected by Down, so active probing can detect the "outage"
		if s.getFaults().Down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok"))
	})
	return mux
}

func (s *Server) setFaults(w http.ResponseWriter, r *http.Request) {
	var f Faults
	if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.SetFaults(f)
	writeJSON(w, 200, f)
}

type chatRequest struct {
	Model         string            `json:"model"`
	Messages      []json.RawMessage `json:"messages"`
	Stream        bool              `json:"stream"`
	MaxTokens     int               `json:"max_tokens"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// Fixed word list; N words output means N completion tokens, which makes exact assertions in tests easy.
var words = strings.Fields("this is a reply from the mock provider used for load tests and fault injection drills in the gateway project")

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	s.reqMu.Lock()
	s.requests++
	s.reqMu.Unlock()
	s.active.Add(1)
	defer s.active.Add(-1)

	f := s.getFaults()
	if f.Down {
		writeErr(w, http.StatusServiceUnavailable, "mock provider is down")
		return
	}
	if f.Hang {
		// Net/http only detects a closed connection (and cancels r.Context()) after the request body
		// has been fully read, so drain it first, then block until the gateway gives up.
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return
	}
	if f.ErrorRate > 0 && rand.Float64() < f.ErrorRate {
		status := f.ErrorStatus
		if status == 0 {
			status = http.StatusInternalServerError
		}
		writeErr(w, status, "mock injected error")
		return
	}

	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if req.Model == "" {
		writeErr(w, http.StatusBadRequest, "model is required")
		return
	}

	promptTokens := 0
	for _, m := range req.Messages {
		promptTokens += len(m)/4 + 1
	}
	n := len(words)
	if req.MaxTokens > 0 && req.MaxTokens < n {
		n = req.MaxTokens
	}

	if !sleepCtx(r, time.Duration(f.FirstTokenDelayMs)*time.Millisecond) {
		return
	}
	id := fmt.Sprintf("chatcmpl-mock-%d", time.Now().UnixNano())
	if !req.Stream {
		s.nonStream(w, r, f, id, req.Model, promptTokens, n)
		return
	}
	s.stream(w, r, f, id, req, promptTokens, n)
}

func (s *Server) nonStream(w http.ResponseWriter, r *http.Request, f Faults, id, model string, prompt, n int) {
	// Non-streaming: wait for the whole generation at the configured output speed
	if f.TokensPerSec > 0 {
		if !sleepCtx(r, time.Duration(float64(n)/f.TokensPerSec*float64(time.Second))) {
			return
		}
	}
	writeJSON(w, 200, map[string]any{
		"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": strings.Join(words[:n], " ")},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": prompt, "completion_tokens": n, "total_tokens": prompt + n},
	})
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, f Faults, id string, req chatRequest, prompt, n int) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl := w.(http.Flusher)

	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		fl.Flush()
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}

	send(chunk(map[string]any{"role": "assistant", "content": ""}, nil))
	var gap time.Duration
	if f.TokensPerSec > 0 {
		gap = time.Duration(float64(time.Second) / f.TokensPerSec)
	}
	for i := 0; i < n; i++ {
		if f.BreakStreamAfter > 0 && i >= f.BreakStreamAfter {
			// Drop the underlying connection without a terminator; the client sees an incomplete stream
			panic(http.ErrAbortHandler)
		}
		if !sleepCtx(r, gap) {
			return
		}
		text := words[i]
		if i > 0 {
			text = " " + text
		}
		send(chunk(map[string]any{"content": text}, nil))
	}
	send(chunk(map[string]any{}, "stop"))
	if req.StreamOptions.IncludeUsage {
		send(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": req.Model,
			"choices": []any{},
			"usage":   map[string]any{"prompt_tokens": prompt, "completion_tokens": n, "total_tokens": prompt + n},
		})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	fl.Flush()
}

// sleepCtx sleeps for d, but returns false immediately if the client disconnects (ctx cancelled).
func sleepCtx(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return r.Context().Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg, "type": "mock_error"}})
}
