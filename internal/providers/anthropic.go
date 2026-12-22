package providers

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
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/ssliu1/llm-gateway/internal/config"
)

// This file converts between the OpenAI chat format (what clients speak) and the Anthropic Messages API.
// Everything is a pure function of its input (plus an injectable clock), so each conversion has golden-file tests.

// unixNow is replaced in tests to make the "created" field deterministic.
var unixNow = func() int64 { return time.Now().Unix() }

const anthropicVersion = "2023-06-01"

// RequestError means the client's request cannot be put into the provider's format. Nothing was sent, so it says
// nothing about the health of the provider.
type RequestError struct {
	Code string // machine-readable code for the client
	Msg  string
}

func (e *RequestError) Error() string { return e.Msg }

// Do sends a request to the provider using the protocol of its kind and always returns an OpenAI-shaped response,
// so everything above this function (retry, streaming, accounting) is protocol independent. A *RequestError means
// the request was not sent because this provider cannot serve it; any other error is the provider's failure.
func Do(ctx context.Context, client *http.Client, p *config.Provider, path, upstreamModel string, body ChatBody) (*http.Response, error) {
	if p.Kind == "anthropic" {
		return anthropicChat(ctx, client, p, path, upstreamModel, body)
	}
	return OpenAIPost(ctx, client, p, path, upstreamModel, body)
}

func anthropicChat(ctx context.Context, client *http.Client, p *config.Provider, path, upstreamModel string, body ChatBody) (*http.Response, error) {
	if path != "/v1/chat/completions" {
		return nil, &RequestError{Code: "endpoint_not_supported", Msg: "this model does not support " + path}
	}
	payload, err := ToAnthropicRequest(body, upstreamModel)
	if err != nil {
		return nil, &RequestError{Code: "invalid_request_format", Msg: "cannot convert the request for this model: " + err.Error()}
	}
	url := strings.TrimRight(p.BaseURL, "/") + "/v1/messages"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build anthropic request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Forward the trace context so the provider (or a proxy in front of it) can join the same trace.
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
	req.Header.Set("anthropic-version", anthropicVersion)
	if p.Secret != "" {
		req.Header.Set("x-api-key", p.Secret)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusOK && body.Bool("stream"):
		resp.Body = NewAnthropicStream(resp.Body, upstreamModel, unixNow)
	case resp.StatusCode == http.StatusOK:
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read anthropic response: %w", err)
		}
		out, err := FromAnthropicResponse(raw, upstreamModel, unixNow())
		if err != nil {
			return nil, fmt.Errorf("convert anthropic response: %w", err)
		}
		resp.Body = io.NopCloser(bytes.NewReader(out))
		resp.ContentLength = int64(len(out))
	case resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests:
		// 4xx: the caller sees it unchanged in meaning but in OpenAI's error shape.
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		out := convertAnthropicError(raw)
		resp.Body = io.NopCloser(bytes.NewReader(out))
		resp.ContentLength = int64(len(out))
	}
	return resp, nil
}

// ---------- request: OpenAI -> Anthropic ----------

type oaMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []oaToolCall    `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type aSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type aBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Source    *aSource        `json:"source,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
}

type aMessage struct {
	Role    string   `json:"role"`
	Content []aBlock `json:"content"`
}

type aTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type aRequest struct {
	Model         string     `json:"model"`
	MaxTokens     int        `json:"max_tokens"`
	System        string     `json:"system,omitempty"`
	Messages      []aMessage `json:"messages"`
	Temperature   *float64   `json:"temperature,omitempty"`
	TopP          *float64   `json:"top_p,omitempty"`
	StopSequences []string   `json:"stop_sequences,omitempty"`
	Stream        bool       `json:"stream,omitempty"`
	Tools         []aTool    `json:"tools,omitempty"`
	ToolChoice    any        `json:"tool_choice,omitempty"`
}

// ToAnthropicRequest converts an OpenAI chat request body into an Anthropic Messages request.
//
//   - system/developer messages are lifted into the top-level "system" field (Anthropic has no system role);
//   - tool results (role "tool") become tool_result blocks inside a user message, assistant tool_calls become tool_use blocks;
//   - consecutive messages of the same role are merged, because Anthropic expects alternating roles;
//   - max_tokens is mandatory for Anthropic; WithOutputLimit has already added the default when the client sent none;
//   - temperature is capped at 1 (OpenAI allows up to 2, Anthropic only 1);
//   - n is dropped: Anthropic has no such parameter and always returns one completion. The gateway still reserves for n
//     completions, because another route of the alias may honor it, and charges the one that was generated.
func ToAnthropicRequest(body ChatBody, upstreamModel string) ([]byte, error) {
	var msgs []oaMessage
	if raw, ok := body["messages"]; ok {
		if err := json.Unmarshal(raw, &msgs); err != nil {
			return nil, errors.New("messages must be a list of chat messages")
		}
	}
	req := aRequest{Model: upstreamModel, Stream: body.Bool("stream"), MaxTokens: body.Int("max_tokens")}
	if v := body.Int("max_completion_tokens"); v > 0 {
		req.MaxTokens = v
	}
	req.System, req.Messages = convertMessages(msgs)
	applySampling(&req, body)

	toolsDisabled, err := applyTools(&req, body)
	if err != nil {
		return nil, err
	}
	if toolsDisabled || len(req.Tools) == 0 {
		req.ToolChoice = nil
	}
	return json.Marshal(req)
}

// convertMessages splits OpenAI messages into the Anthropic system prompt and an alternating user/assistant list.
func convertMessages(msgs []oaMessage) (system string, out []aMessage) {
	var systemParts []string
	appendMsg := func(role string, blocks []aBlock) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			return
		}
		out = append(out, aMessage{Role: role, Content: blocks})
	}
	for _, m := range msgs {
		switch m.Role {
		case "system", "developer":
			if t := textOf(m.Content); t != "" {
				systemParts = append(systemParts, t)
			}
		case "assistant":
			blocks := contentBlocks(m.Content)
			for _, tc := range m.ToolCalls {
				input := json.RawMessage(tc.Function.Arguments)
				if !json.Valid(input) || len(bytes.TrimSpace(input)) == 0 {
					input = json.RawMessage("{}")
				}
				blocks = append(blocks, aBlock{Type: "tool_use", ID: tc.ID, Name: tc.Function.Name, Input: input})
			}
			appendMsg("assistant", blocks)
		case "tool":
			appendMsg("user", []aBlock{{Type: "tool_result", ToolUseID: m.ToolCallID, Content: textOf(m.Content)}})
		default: // "user" and anything unknown
			appendMsg("user", contentBlocks(m.Content))
		}
	}
	return strings.Join(systemParts, "\n\n"), out
}

// applySampling copies temperature, top_p and stop sequences. Fields that cannot be parsed are dropped.
func applySampling(req *aRequest, body ChatBody) {
	if raw, ok := body["temperature"]; ok {
		var t float64
		if json.Unmarshal(raw, &t) == nil {
			if t > 1 {
				t = 1
			}
			req.Temperature = &t
		}
	}
	if raw, ok := body["top_p"]; ok {
		var t float64
		if json.Unmarshal(raw, &t) == nil {
			req.TopP = &t
		}
	}
	if raw, ok := body["stop"]; ok {
		var one string
		var many []string
		if json.Unmarshal(raw, &one) == nil && one != "" {
			req.StopSequences = []string{one}
		} else if json.Unmarshal(raw, &many) == nil {
			req.StopSequences = many
		}
	}
}

// applyTools converts tool definitions and tool_choice. It reports whether tool_choice was "none", in which case
// no tools are sent at all (Anthropic has no "none" option).
func applyTools(req *aRequest, body ChatBody) (toolsDisabled bool, err error) {
	if raw, ok := body["tool_choice"]; ok {
		var s string
		var obj struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		switch {
		case json.Unmarshal(raw, &s) == nil:
			switch s {
			case "auto":
				req.ToolChoice = map[string]string{"type": "auto"}
			case "required":
				req.ToolChoice = map[string]string{"type": "any"}
			case "none":
				toolsDisabled = true
			}
		case json.Unmarshal(raw, &obj) == nil && obj.Function.Name != "":
			req.ToolChoice = map[string]string{"type": "tool", "name": obj.Function.Name}
		}
	}
	raw, ok := body["tools"]
	if !ok || toolsDisabled {
		return toolsDisabled, nil
	}
	var tools []oaTool
	if err := json.Unmarshal(raw, &tools); err != nil {
		return false, errors.New("tools must be a list of function tools")
	}
	for _, t := range tools {
		schema := t.Function.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		req.Tools = append(req.Tools, aTool{Name: t.Function.Name, Description: t.Function.Description, InputSchema: schema})
	}
	return false, nil
}

// textOf flattens an OpenAI message content (a string or an array of parts) into plain text.
func textOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []oaPart
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// contentBlocks converts message content into Anthropic blocks (text and images).
func contentBlocks(raw json.RawMessage) []aBlock {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" {
			return nil
		}
		return []aBlock{{Type: "text", Text: s}}
	}
	var parts []oaPart
	if json.Unmarshal(raw, &parts) != nil {
		return nil
	}
	var out []aBlock
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" {
				out = append(out, aBlock{Type: "text", Text: p.Text})
			}
		case "image_url":
			out = append(out, aBlock{Type: "image", Source: imageSource(p.ImageURL.URL)})
		}
	}
	return out
}

// imageSource turns a data: URL into a base64 source and anything else into a URL source.
func imageSource(url string) *aSource {
	if rest, ok := strings.CutPrefix(url, "data:"); ok {
		if meta, data, found := strings.Cut(rest, ","); found {
			return &aSource{Type: "base64", MediaType: strings.TrimSuffix(meta, ";base64"), Data: data}
		}
	}
	return &aSource{Type: "url", URL: url}
}

// ---------- response: Anthropic -> OpenAI ----------

type aResponse struct {
	ID         string `json:"id"`
	Model      string `json:"model"`
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	} `json:"content"`
	Usage aUsage `json:"usage"`
}

// aUsage is Anthropic's usage object. Its three input counts do not overlap: input_tokens is only what was neither
// read from the prompt cache nor written to it, so the size of the prompt is their sum.
type aUsage struct {
	InputTokens         int `json:"input_tokens"`
	CacheReadTokens     int `json:"cache_read_input_tokens"`
	CacheCreationTokens int `json:"cache_creation_input_tokens"`
	OutputTokens        int `json:"output_tokens"`
}

type oaUsage struct {
	PromptTokens     int              `json:"prompt_tokens"`
	CompletionTokens int              `json:"completion_tokens"`
	TotalTokens      int              `json:"total_tokens"`
	PromptDetails    *oaPromptDetails `json:"prompt_tokens_details,omitempty"`
}

type oaPromptDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// toOpenAI converts the counts. In OpenAI's format prompt_tokens is the whole prompt and cached_tokens a part of it.
// Tokens written to the cache count as normal input, because OpenAI's format has no common field for them.
func (u aUsage) toOpenAI() oaUsage {
	read := max(u.CacheReadTokens, 0)
	prompt := u.InputTokens + read + max(u.CacheCreationTokens, 0)
	out := oaUsage{PromptTokens: prompt, CompletionTokens: u.OutputTokens, TotalTokens: prompt + u.OutputTokens}
	if read > 0 {
		out.PromptDetails = &oaPromptDetails{CachedTokens: read}
	}
	return out
}

type oaRespToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaRespMessage struct {
	Role      string           `json:"role"`
	Content   *string          `json:"content"`
	ToolCalls []oaRespToolCall `json:"tool_calls,omitempty"`
}

type oaResponse struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int           `json:"index"`
		Message      oaRespMessage `json:"message"`
		FinishReason string        `json:"finish_reason"`
	} `json:"choices"`
	Usage oaUsage `json:"usage"`
}

// finishReason maps Anthropic stop reasons to OpenAI finish reasons.
func finishReason(r string) string {
	switch r {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default: // end_turn, stop_sequence, anything else
		return "stop"
	}
}

// FromAnthropicResponse converts a non-streaming Anthropic message into an OpenAI chat.completion.
func FromAnthropicResponse(raw []byte, model string, created int64) ([]byte, error) {
	var in aResponse
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("parse anthropic response: %w", err)
	}
	msg := oaRespMessage{Role: "assistant"}
	var text strings.Builder
	for _, b := range in.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			tc := oaRespToolCall{ID: b.ID, Type: "function"}
			tc.Function.Name = b.Name
			tc.Function.Arguments = string(b.Input)
			if tc.Function.Arguments == "" {
				tc.Function.Arguments = "{}"
			}
			msg.ToolCalls = append(msg.ToolCalls, tc)
		}
	}
	// OpenAI sends content: null when the model only called tools.
	if text.Len() > 0 || len(msg.ToolCalls) == 0 {
		s := text.String()
		msg.Content = &s
	}
	out := oaResponse{ID: "chatcmpl-" + in.ID, Object: "chat.completion", Created: created, Model: model,
		Usage: in.Usage.toOpenAI()}
	out.Choices = append(out.Choices, struct {
		Index        int           `json:"index"`
		Message      oaRespMessage `json:"message"`
		FinishReason string        `json:"finish_reason"`
	}{Index: 0, Message: msg, FinishReason: finishReason(in.StopReason)})
	return json.Marshal(out)
}

// convertAnthropicError rewrites {"type":"error","error":{"type","message"}} into OpenAI's {"error":{...}} shape.
func convertAnthropicError(raw []byte) []byte {
	var in struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	msg, typ := string(raw), "upstream_error"
	if json.Unmarshal(raw, &in) == nil && in.Error.Message != "" {
		msg, typ = in.Error.Message, in.Error.Type
	}
	out, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": nil}})
	return out
}

// ---------- streaming: Anthropic SSE -> OpenAI chat.completion.chunk SSE ----------

type oaToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaDelta struct {
	Role      string            `json:"role,omitempty"`
	Content   *string           `json:"content,omitempty"`
	ToolCalls []oaToolCallDelta `json:"tool_calls,omitempty"`
}

type oaChoice struct {
	Index        int     `json:"index"`
	Delta        oaDelta `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

type oaChunk struct {
	ID      string     `json:"id"`
	Object  string     `json:"object"`
	Created int64      `json:"created"`
	Model   string     `json:"model"`
	Choices []oaChoice `json:"choices"`
	Usage   *oaUsage   `json:"usage,omitempty"`
}

// anthropicStream is an io.ReadCloser that reads Anthropic's event stream and yields OpenAI-style SSE.
//
//	message_start        -> first chunk with the assistant role (and remembers the usage so far)
//	content_block_start  -> for tool_use blocks, a tool_calls delta carrying id and name
//	content_block_delta  -> text_delta becomes a content delta, input_json_delta a tool_calls arguments delta
//	message_delta        -> chunk with finish_reason (and updates the usage)
//	message_stop         -> final usage chunk, then data: [DONE]
//
// It is a pull-based reader (no goroutine): Read converts one upstream event at a time, so backpressure from a slow
// client still propagates to the upstream connection. If the upstream ends before message_stop, Read returns
// io.ErrUnexpectedEOF, which the forwarder reports to the client as a stream error.
type anthropicStream struct {
	src     io.ReadCloser
	sc      *bufio.Scanner
	model   string
	created int64

	id          string
	usage       aUsage
	finish      string
	nextTool    int
	blockToTool map[int]int

	buf  bytes.Buffer
	done bool
}

// NewAnthropicStream wraps an Anthropic SSE body. now supplies the "created" timestamp.
func NewAnthropicStream(src io.ReadCloser, model string, now func() int64) io.ReadCloser {
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	return &anthropicStream{src: src, sc: sc, model: model, created: now(), blockToTool: map[int]int{}}
}

// Close closes the upstream stream.
func (s *anthropicStream) Close() error { return s.src.Close() }

// Read returns OpenAI-format SSE converted on the fly from the Anthropic event stream.
func (s *anthropicStream) Read(p []byte) (int, error) {
	for s.buf.Len() == 0 {
		if s.done {
			return 0, io.EOF
		}
		if err := s.step(); err != nil {
			return 0, err
		}
	}
	return s.buf.Read(p)
}

// step consumes upstream lines until at least one event was processed.
func (s *anthropicStream) step() error {
	for s.sc.Scan() {
		line := s.sc.Text()
		payload, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue // "event:" lines, blank lines and comments carry nothing we need: the data JSON has its own type
		}
		return s.handle(strings.TrimSpace(payload))
	}
	if err := s.sc.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func (s *anthropicStream) emit(c oaChunk) {
	c.ID, c.Object, c.Created, c.Model = "chatcmpl-"+s.id, "chat.completion.chunk", s.created, s.model
	b, _ := json.Marshal(c)
	s.buf.WriteString("data: ")
	s.buf.Write(b)
	s.buf.WriteString("\n\n")
}

func (s *anthropicStream) handle(payload string) error {
	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID    string `json:"id"`
			Usage aUsage `json:"usage"`
		} `json:"message"`
		ContentBlock struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage json.RawMessage `json:"usage"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return fmt.Errorf("parse anthropic event: %w", err)
	}
	switch ev.Type {
	case "message_start":
		s.id = ev.Message.ID
		s.usage = ev.Message.Usage
		empty := ""
		s.emit(oaChunk{Choices: []oaChoice{{Delta: oaDelta{Role: "assistant", Content: &empty}}}})
	case "content_block_start":
		if ev.ContentBlock.Type == "tool_use" {
			idx := s.nextTool
			s.nextTool++
			s.blockToTool[ev.Index] = idx
			tc := oaToolCallDelta{Index: idx, ID: ev.ContentBlock.ID, Type: "function"}
			tc.Function.Name = ev.ContentBlock.Name
			s.emit(oaChunk{Choices: []oaChoice{{Delta: oaDelta{ToolCalls: []oaToolCallDelta{tc}}}}})
		}
	case "content_block_delta":
		switch ev.Delta.Type {
		case "text_delta":
			t := ev.Delta.Text
			s.emit(oaChunk{Choices: []oaChoice{{Delta: oaDelta{Content: &t}}}})
		case "input_json_delta":
			tc := oaToolCallDelta{Index: s.blockToTool[ev.Index]}
			tc.Function.Arguments = ev.Delta.PartialJSON
			s.emit(oaChunk{Choices: []oaChoice{{Delta: oaDelta{ToolCalls: []oaToolCallDelta{tc}}}}})
		}
		// other delta types (e.g. thinking) have no OpenAI equivalent and are dropped
	case "message_delta":
		// The counts are running totals. Decoding over the earlier ones replaces those that are sent again and keeps the
		// rest: usually only output_tokens comes here, but the input counts may be repeated. The error is ignored on
		// purpose: a missing usage or a field of an unexpected type changes nothing.
		_ = json.Unmarshal(ev.Usage, &s.usage)
		fr := finishReason(ev.Delta.StopReason)
		s.finish = fr
		s.emit(oaChunk{Choices: []oaChoice{{Delta: oaDelta{}, FinishReason: &fr}}})
	case "message_stop":
		u := s.usage.toOpenAI()
		s.emit(oaChunk{Choices: []oaChoice{}, Usage: &u})
		s.buf.WriteString("data: [DONE]\n\n")
		s.done = true
	case "error":
		return errors.New("anthropic stream error: " + ev.Error.Type + ": " + ev.Error.Message)
	}
	// "ping" and unknown event types are ignored
	return nil
}
