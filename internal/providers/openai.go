// Package providers sends requests to upstream providers: OpenAI-compatible ones (including the mock) and Anthropic.
package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/ssliu1/llm-gateway/internal/config"
)

// NewHTTPClient creates the shared upstream client.
//
// Why tune the Transport: the default MaxIdleConnsPerHost is only 2, so under high concurrency to one provider
// most connections are closed after use and every request pays a new TCP/TLS handshake. Raising it lets connections be reused.
// No overall Timeout is set (streams can run for a long time and an overall timeout would cut healthy streams),
// only a response-header timeout, so a hung upstream fails fast and triggers retry/failover.
func NewHTTPClient(headerTimeout time.Duration) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          1000,
		MaxIdleConnsPerHost:   200,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		ForceAttemptHTTP2:     true,
	}}
}

// ChatBody is a "half-parsed" client request body: we only look at a few fields and pass the rest through untouched,
// so new fields such as tools or response_format are never silently dropped by the gateway.
type ChatBody map[string]json.RawMessage

// ParseChatBody parses the request body.
func ParseChatBody(b []byte) (ChatBody, error) {
	var m ChatBody
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("request body is not valid JSON: %w", err)
	}
	return m, nil
}

// String returns a top-level string field, or "" if it is missing or not a string.
func (b ChatBody) String(key string) string {
	var s string
	if raw, ok := b[key]; ok {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

// Int returns a top-level integer field, or 0 if it is missing or not an integer.
func (b ChatBody) Int(key string) int {
	n, _, _ := b.OptionalInt(key)
	return n
}

// OptionalInt reads a top-level integer field. set is false when the field is missing or null. Anything that is not a
// whole number is an error, so the gateway never reserves for a default while the provider sees another value.
// 100.0 counts as 100: JSON does not tell the two apart.
func (b ChatBody) OptionalInt(key string) (n int, set bool, err error) {
	raw, ok := b[key]
	if !ok || string(raw) == "null" {
		return 0, false, nil
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
		return 0, true, fmt.Errorf("%s must be an integer", key)
	}
	return int(f), true, nil
}

// Bool returns a top-level boolean field, or false if it is missing or not a boolean.
func (b ChatBody) Bool(key string) bool {
	var v bool
	if raw, ok := b[key]; ok {
		_ = json.Unmarshal(raw, &v)
	}
	return v
}

// WithOutputLimit returns a copy of the chat body with defaultMax added if the client set no output limit. The gateway
// reserves balance for defaultMax tokens; a provider that is not told could write more, and that part would be free.
// A limit set by the client keeps its name.
func WithOutputLimit(body ChatBody, p *config.Provider, defaultMax int) ChatBody {
	out := maps.Clone(body)
	limited := false
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		if body.Int(field) > 0 {
			limited = true
		} else {
			delete(out, field) // null and 0 mean "not set" here; a provider may read 0 differently
		}
	}
	if !limited {
		out[outputLimitField(p)] = json.RawMessage(strconv.Itoa(defaultMax))
	}
	return out
}

// outputLimitField returns the name of the limit field for provider p. OpenAI's reasoning models refuse max_tokens;
// some compatible servers only know max_tokens.
func outputLimitField(p *config.Provider) string {
	if u, err := url.Parse(p.BaseURL); err == nil && strings.EqualFold(u.Hostname(), "api.openai.com") {
		return "max_completion_tokens"
	}
	return "max_tokens"
}

// OpenAIPost sends a request (chat completions, embeddings or rerank, selected by path) to an OpenAI-compatible
// upstream and returns the *http.Response once headers arrive (the caller closes Body).
// It replaces model with the real upstream model name; for streaming it forces include_usage so the last chunk carries token usage.
func OpenAIPost(ctx context.Context, client *http.Client, p *config.Provider, path, upstreamModel string, body ChatBody) (*http.Response, error) {
	out := make(ChatBody, len(body)+1)
	for k, v := range body {
		out[k] = v
	}
	out["model"], _ = json.Marshal(upstreamModel)
	if body.Bool("stream") {
		out["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	payload, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("marshal upstream request: %w", err)
	}
	endpoint := strings.TrimRight(p.BaseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Forward the trace context so the provider (or a proxy in front of it) can join the same trace.
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
	if p.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+p.Secret)
	}
	return client.Do(req)
}
