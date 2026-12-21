// Package mockprovider simulates an LLM provider (OpenAI-compatible API) for tests, load tests and fault drills.
// All tests and load tests use only this; no paid real API is ever called.
package mockprovider

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"math/rand"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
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
	// StallAfterHeaders: answer 200 with event-stream headers, then send nothing until the client gives up. Unlike
	// Hang, the response headers arrive, so only a first-byte timeout (not the header timeout) can detect it. The
	// health probe (GET /v1/models) keeps answering, as a provider that stalls on generation often does.
	StallAfterHeaders bool `json:"stall_after_headers"`
	// OutputTokens: >0 makes every chat reply this many tokens long (the word list repeated), whatever max_tokens
	// says. For tests that need a response larger than the socket buffers, such as a client that stops reading.
	OutputTokens int `json:"output_tokens"`
	// StreamChunkPad: >0 adds a field of this many bytes ("x_pad", ignored by clients) to every streamed chunk, so a
	// stream fills the socket buffers after a few chunks even when the machine is slow (race detector, CI).
	StreamChunkPad int `json:"stream_chunk_pad"`
}

// Speed makes the mock answer as slowly as a real provider. It is meant for the demo; the zero value answers at once.
// Unlike Faults it is fixed at startup, so resetting the faults does not change it and it is not reported as a fault.
type Speed struct {
	FirstToken   time.Duration // average time before an answer starts
	TokensPerSec float64       // output speed; 0 means unthrottled
}

// Server is the mock provider.
type Server struct {
	speed Speed

	mu     sync.RWMutex
	faults Faults

	reqMu    sync.Mutex
	requests int64        // total chat requests received; tests use it to assert how many times upstream was called
	active   atomic.Int64 // requests currently in flight; tests use it to assert upstream was cancelled after the client disconnected
}

// New returns a mock provider with no faults enabled that answers as fast as possible.
func New() *Server { return &Server{} }

// NewWithSpeed returns a mock provider with no faults enabled that takes its time to answer.
func NewWithSpeed(speed Speed) *Server { return &Server{speed: speed} }

// think waits for the given share of the first token time, 50% more or less at random. It returns false if the client
// disconnects.
func (s *Server) think(r *http.Request, share float64) bool {
	return sleepCtx(r, time.Duration(float64(s.speed.FirstToken)*share*(0.5+rand.Float64())))
}

// Active returns the number of chat requests currently in flight.
func (s *Server) Active() int64 { return s.active.Load() }

// Requests returns the number of chat-type requests received so far.
func (s *Server) Requests() int64 {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	return s.requests
}

// SetFaults replaces the fault configuration; it takes effect for the next request.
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
	mux.HandleFunc("GET /v1/models", s.models)
	mux.HandleFunc("POST /v1/messages", s.anthropicMessages)
	mux.HandleFunc("POST /v1/embeddings", s.embeddings)
	mux.HandleFunc("POST /v1/rerank", s.rerank)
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

// begin counts the request and applies the injected faults. It returns false when the request has already been answered
// (outage, hang, injected error). The returned done func must be called when the handler finishes.
func (s *Server) begin(w http.ResponseWriter, r *http.Request) (f Faults, done func(), ok bool) {
	s.reqMu.Lock()
	s.requests++
	s.reqMu.Unlock()
	s.active.Add(1)
	done = func() { s.active.Add(-1) }

	f = s.getFaults()
	if f.Down {
		writeErr(w, http.StatusServiceUnavailable, "mock provider is down")
		return f, done, false
	}
	if f.Hang {
		// Net/http only detects a closed connection (and cancels r.Context()) after the request body
		// has been fully read, so drain it first, then block until the gateway gives up.
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return f, done, false
	}
	if f.StallAfterHeaders {
		io.Copy(io.Discard, r.Body) // as for Hang: the closed connection is only noticed after the body was read
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
		return f, done, false
	}
	if f.ErrorRate > 0 && rand.Float64() < f.ErrorRate {
		status := f.ErrorStatus
		if status == 0 {
			status = http.StatusInternalServerError
		}
		writeErr(w, status, "mock injected error")
		return f, done, false
	}
	if f.TokensPerSec == 0 {
		f.TokensPerSec = s.speed.TokensPerSec
	}
	return f, done, s.think(r, 1)
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	f, done, ok := s.begin(w, r)
	defer done()
	if !ok {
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
	if f.OutputTokens > 0 {
		n = f.OutputTokens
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
			"message":       map[string]any{"role": "assistant", "content": replyText(n)},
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
	pad := strings.Repeat("x", max(f.StreamChunkPad, 0))
	chunk := func(delta map[string]any, finish any) map[string]any {
		c := map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		if pad != "" {
			c["x_pad"] = pad
		}
		return c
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
		text := words[i%len(words)]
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

// replyText is the reply of n tokens: the word list, repeated when n is longer than it.
func replyText(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(words[i%len(words)])
	}
	return b.String()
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

// embeddings returns a deterministic vector per input text, so the same text always yields the same vector.
// A model whose name contains "lexical" gets LexicalEmbedding (texts that share words are close); any other model
// gets an 8-dimensional vector derived from the text's SHA-256 (unrelated to meaning). usage.prompt_tokens is
// len/4+1 per input.
func (s *Server) embeddings(w http.ResponseWriter, r *http.Request) {
	_, done, ok := s.begin(w, r)
	defer done()
	if !ok {
		return
	}
	var req struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model == "" {
		writeErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	var inputs []string
	if err := json.Unmarshal(req.Input, &inputs); err != nil {
		var one string
		if err := json.Unmarshal(req.Input, &one); err != nil {
			writeErr(w, http.StatusBadRequest, "input must be a string or an array of strings")
			return
		}
		inputs = []string{one}
	}
	tokens := 0
	data := make([]any, 0, len(inputs))
	for i, in := range inputs {
		tokens += len(in)/4 + 1
		var vec []float64
		if strings.Contains(req.Model, "lexical") {
			vec = LexicalEmbedding(in)
		} else {
			sum := sha256.Sum256([]byte(in))
			vec = make([]float64, 8)
			for j := range vec {
				vec[j] = float64(sum[j]) / 255
			}
		}
		data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": vec})
	}
	writeJSON(w, 200, map[string]any{
		"object": "list", "model": req.Model, "data": data,
		"usage": map[string]any{"prompt_tokens": tokens, "total_tokens": tokens},
	})
}

// rerank scores each document with a hash of query+document and returns them sorted by score (Jina/Cohere style).
func (s *Server) rerank(w http.ResponseWriter, r *http.Request) {
	_, done, ok := s.begin(w, r)
	defer done()
	if !ok {
		return
	}
	var req struct {
		Model     string   `json:"model"`
		Query     string   `json:"query"`
		Documents []string `json:"documents"`
		TopN      int      `json:"top_n"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model == "" {
		writeErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	type result struct {
		Index int     `json:"index"`
		Score float64 `json:"relevance_score"`
	}
	results := make([]result, 0, len(req.Documents))
	tokens := len(req.Query)/4 + 1
	for i, d := range req.Documents {
		sum := sha256.Sum256([]byte(req.Query + "\x00" + d))
		results = append(results, result{Index: i, Score: float64(sum[0]) / 255})
		tokens += len(d)/4 + 1
	}
	sort.SliceStable(results, func(a, b int) bool { return results[a].Score > results[b].Score })
	if req.TopN > 0 && req.TopN < len(results) {
		results = results[:req.TopN]
	}
	writeJSON(w, 200, map[string]any{
		"model": req.Model, "results": results,
		"usage": map[string]any{"total_tokens": tokens},
	})
}

// models is the target of the gateway's active health probe. It honors Down and Hang but is not counted as a chat request.
func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	f := s.getFaults()
	if f.Down {
		writeErr(w, http.StatusServiceUnavailable, "mock provider is down")
		return
	}
	if f.Hang {
		<-r.Context().Done()
		return
	}
	if !s.think(r, 0.1) { // a list is quicker than an answer
		return
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": []any{map[string]any{"id": "mock-chat", "object": "model"}}})
}

// anthropicMessages simulates the Anthropic Messages API (non-streaming and the streaming event sequence).
// Like the real API it rejects requests without max_tokens or without the anthropic-version header.
func (s *Server) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	f, done, ok := s.begin(w, r)
	defer done()
	if !ok {
		return
	}
	writeAnthropicErr := func(status int, typ, msg string) {
		writeJSON(w, status, map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg}})
	}
	if r.Header.Get("anthropic-version") == "" {
		writeAnthropicErr(400, "invalid_request_error", "anthropic-version header is required")
		return
	}
	var req struct {
		Model     string            `json:"model"`
		MaxTokens int               `json:"max_tokens"`
		System    string            `json:"system"`
		Messages  []json.RawMessage `json:"messages"`
		Stream    bool              `json:"stream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAnthropicErr(400, "invalid_request_error", "invalid json")
		return
	}
	if req.MaxTokens <= 0 {
		writeAnthropicErr(400, "invalid_request_error", "max_tokens: Field required")
		return
	}
	for _, m := range req.Messages {
		var probe struct {
			Role string `json:"role"`
		}
		_ = json.Unmarshal(m, &probe) // a message that does not parse simply has no role
		if probe.Role == "system" {
			writeAnthropicErr(400, "invalid_request_error", "messages: system role is not allowed, use the top-level system field")
			return
		}
	}
	inputTokens := len(req.System)/4 + 1
	for _, m := range req.Messages {
		inputTokens += len(m)/4 + 1
	}
	n := len(words)
	stop := "end_turn"
	if req.MaxTokens < n {
		n, stop = req.MaxTokens, "max_tokens"
	}
	if !sleepCtx(r, time.Duration(f.FirstTokenDelayMs)*time.Millisecond) {
		return
	}
	id := fmt.Sprintf("msg_mock_%d", time.Now().UnixNano())
	if !req.Stream {
		if f.TokensPerSec > 0 && !sleepCtx(r, time.Duration(float64(n)/f.TokensPerSec*float64(time.Second))) {
			return
		}
		writeJSON(w, 200, map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": req.Model,
			"content":     []any{map[string]any{"type": "text", "text": strings.Join(words[:n], " ")}},
			"stop_reason": stop, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": inputTokens, "output_tokens": n},
		})
		return
	}

	s.anthropicStream(w, r, f, id, req.Model, inputTokens, n, stop)
}

// anthropicStream writes the Anthropic streaming event sequence: message_start, content blocks, message_delta, message_stop.
func (s *Server) anthropicStream(w http.ResponseWriter, r *http.Request, f Faults, id, model string, inputTokens, n int, stop string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl := w.(http.Flusher)
	send := func(event string, v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		fl.Flush()
	}
	send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": model, "content": []any{},
		"stop_reason": nil, "usage": map[string]any{"input_tokens": inputTokens, "output_tokens": 1}}})
	send("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""}})
	send("ping", map[string]any{"type": "ping"})
	var gap time.Duration
	if f.TokensPerSec > 0 {
		gap = time.Duration(float64(time.Second) / f.TokensPerSec)
	}
	for i := 0; i < n; i++ {
		if f.BreakStreamAfter > 0 && i >= f.BreakStreamAfter {
			panic(http.ErrAbortHandler)
		}
		if !sleepCtx(r, gap) {
			return
		}
		text := words[i]
		if i > 0 {
			text = " " + text
		}
		send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text}})
	}
	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	send("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": n}})
	send("message_stop", map[string]any{"type": "message_stop"})
}

// LexicalDims is the length of a LexicalEmbedding vector.
const LexicalDims = 256

// LexicalEmbedding is a free, local stand-in for a real embedding model: a hashed bag of the text's lower-cased
// words and of each word's character trigrams, normalized to unit length. Texts that share words (or word stems,
// through the trigrams) get a high cosine similarity. It knows nothing about meaning: synonyms score low, and
// "A to B" scores the same as "B to A". Each feature is hashed to one of LexicalDims positions with a hash-derived
// sign, so unrelated features colliding on a position tend to cancel instead of adding up.
func LexicalEmbedding(text string) []float64 {
	vec := make([]float64, LexicalDims)
	add := func(feature string, weight float64) {
		h := fnv.New32a()
		h.Write([]byte(feature))
		sum := h.Sum32()
		sign := 1.0
		if sum&(1<<31) != 0 {
			sign = -1
		}
		vec[sum%LexicalDims] += sign * weight
	}
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	for _, w := range words {
		add("w:"+w, 1)
		padded := []rune("^" + w + "$")
		for i := 0; i+3 <= len(padded); i++ {
			add("t:"+string(padded[i:i+3]), 0.5)
		}
	}
	var norm float64
	for _, v := range vec {
		norm += v * v
	}
	if norm == 0 {
		return vec
	}
	norm = math.Sqrt(norm)
	for i := range vec {
		vec[i] /= norm
	}
	return vec
}
