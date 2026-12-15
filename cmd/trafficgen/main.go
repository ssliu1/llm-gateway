// Command trafficgen keeps a steady, varied stream of requests flowing through the gateway so the console has
// something to show during demos: several models, streaming and plain replies, repeated requests that hit the
// cache, and a small share of requests that fail on purpose (bad key, unknown model).
//
// The traffic is for display only. Nothing it produces is used as a benchmark result.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"time"
)

// request describes one call to send.
type request struct {
	path string
	key  string
	body string
}

var prompts = []string{
	"Summarise the benefits of a circuit breaker.",
	"Write a haiku about rate limiting.",
	"What is the difference between a token bucket and a leaky bucket?",
	"Explain idempotency keys in one paragraph.",
	"Give me three tips for tracing a slow request.",
	"Why do gateways freeze balance before calling a model?",
}

// pick chooses the next request. The mix is deliberately simple: roughly 6% fail on purpose, 20% repeat an identical
// request (cache hits after the first), the rest are fresh chat calls spread over the available models.
func pick(r *rand.Rand, goodKey string) request {
	n := r.Intn(100)
	switch {
	case n < 3:
		return request{"/v1/chat/completions", "sk-gw-not-a-real-key", `{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}`}
	case n < 6:
		return request{"/v1/chat/completions", goodKey, `{"model":"no-such-model","messages":[{"role":"user","content":"hi"}]}`}
	case n < 16:
		return request{"/v1/embeddings", goodKey, `{"model":"embed-default","input":"the same text every time"}`}
	case n < 22:
		return request{"/v1/chat/completions", goodKey, `{"model":"chat-default","temperature":0,"messages":[{"role":"user","content":"What is an API gateway?"}]}`}
	case n < 26:
		return request{"/v1/rerank", goodKey, `{"model":"rerank-default","query":"gateway","documents":["a proxy for APIs","a garden gate","a router"]}`}
	}
	model := "chat-default"
	if r.Intn(4) == 0 {
		model = "claude-default"
	}
	stream := r.Intn(2) == 0
	return request{"/v1/chat/completions", goodKey, fmt.Sprintf(
		`{"model":%q,"stream":%t,"max_tokens":%d,"messages":[{"role":"user","content":%q}]}`,
		model, stream, 20+r.Intn(60), prompts[r.Intn(len(prompts))]+" "+strconv.Itoa(r.Intn(1000)))}
}

func main() {
	target := env("TARGET_URL", "http://gateway:8080")
	key := env("API_KEY", "sk-gw-dev-local-key")
	rate, err := strconv.ParseFloat(env("RATE", "4"), 64)
	if err != nil || rate <= 0 {
		slog.Error("RATE must be a positive number of requests per second")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	client := &http.Client{Timeout: 30 * time.Second}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	slog.Info("traffic generator started", "target", target, "rate_per_sec", rate)

	// Requests are sent without waiting for the previous one, so a slow or hanging provider does not slow the stream.
	tick := time.NewTicker(time.Duration(float64(time.Second) / rate))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			req := pick(r, key)
			go send(ctx, client, target, req)
		}
	}
}

// send performs one request and drains the reply; the outcome is visible in the console, so errors are only logged at debug level.
func send(ctx context.Context, c *http.Client, target string, r request) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target+r.path, bytes.NewReader([]byte(r.body)))
	if err != nil {
		slog.Error("building request failed", "err", err)
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+r.key)
	resp, err := c.Do(httpReq)
	if err != nil {
		slog.Debug("request failed", "path", r.path, "err", err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
