// Command trafficgen keeps a steady, varied stream of requests flowing through the gateway so the console has
// something to show during demos: small agents that work on tasks, embeddings, rerank, repeated requests that hit
// the cache, and a small share of requests that fail on purpose (bad key, unknown model).
//
// The traffic is for display only. Nothing it produces is used as a benchmark result.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"
)

// request describes one call to send.
type request struct {
	path string
	key  string
	body string
}

var tasks = []string{
	"Fix the failing test in ticket %d.",
	"Summarise the customer feedback in report %d.",
	"Find out why order %d was shipped late.",
	"Update the documentation for change %d.",
	"Check invoice %d against the contract.",
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// agent works on one task. Like a real agent it sends the whole conversation with every call, so the gateway sees
// one task that gets more expensive with each call.
type agent struct {
	key       string
	model     string
	stream    bool
	messages  []message
	callsLeft int
}

func newAgent(r *rand.Rand, keys []string) *agent {
	model := "chat-default"
	if r.Intn(3) == 0 {
		model = "claude-default"
	}
	return &agent{
		key:       keys[r.Intn(len(keys))],
		model:     model,
		stream:    r.Intn(2) == 0,
		messages:  []message{{"user", fmt.Sprintf(tasks[r.Intn(len(tasks))], 1000+r.Intn(9000))}},
		callsLeft: 3 + r.Intn(25),
	}
}

// next returns the agent's next call and adds a step to the conversation. Sometimes there is no new step, so the same
// call is sent again and, without streaming, answered from the cache.
func (a *agent) next(r *rand.Rand) request {
	body, _ := json.Marshal(map[string]any{
		"model": a.model, "stream": a.stream, "temperature": 0, "max_tokens": 80, "messages": a.messages,
	})
	a.callsLeft--
	if r.Intn(6) > 0 {
		a.messages = append(a.messages,
			message{"assistant", "I need to look at one more file."},
			message{"user", "Result: " + strings.Repeat("one more line of text. ", 5+r.Intn(30))})
	}
	return request{"/v1/chat/completions", a.key, string(body)}
}

// pick chooses the next request. The mix is deliberately simple: roughly 6% fail on purpose, 14% are embeddings and
// rerank, and the rest are the next call of the agent.
func pick(r *rand.Rand, goodKey string, a *agent) request {
	n := r.Intn(100)
	switch {
	case n < 3:
		return request{"/v1/chat/completions", "sk-gw-not-a-real-key", `{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}`}
	case n < 6:
		return request{"/v1/chat/completions", goodKey, `{"model":"no-such-model","messages":[{"role":"user","content":"hi"}]}`}
	case n < 16:
		return request{"/v1/embeddings", goodKey, `{"model":"embed-default","input":"the same text every time"}`}
	case n < 20:
		return request{"/v1/rerank", goodKey, `{"model":"rerank-default","query":"gateway","documents":["a proxy for APIs","a garden gate","a router"]}`}
	}
	return a.next(r)
}

func main() {
	target := env("TARGET_URL", "http://gateway:8080")
	key := env("API_KEY", "sk-gw-dev-local-key")
	keys := []string{key}
	if k := env("AGENT_KEY", ""); k != "" {
		keys = append(keys, k)
	}
	rate, err := strconv.ParseFloat(env("RATE", "2"), 64)
	if err != nil || rate <= 0 {
		slog.Error("RATE must be a positive number of requests per second")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	client := &http.Client{Timeout: 30 * time.Second}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	slog.Info("traffic generator started", "target", target, "rate_per_sec", rate)

	// An agent waits for its answer before the next call. There are enough of them that one is nearly always free, so
	// a slow provider hardly slows the stream.
	idle := make(chan *agent, int(rate*6)+1)
	for range cap(idle) {
		idle <- newAgent(r, keys)
	}
	tick := time.NewTicker(time.Duration(float64(time.Second) / rate))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		select {
		case a := <-idle:
			if a.callsLeft <= 0 {
				a = newAgent(r, keys)
			}
			req := pick(r, key, a)
			go func() {
				if stopped := send(ctx, client, target, req); stopped {
					a.callsLeft = 0
				}
				idle <- a
			}()
		default: // every agent is waiting for an answer
		}
	}
}

// send performs one request and drains the reply. It reports whether the gateway stopped the agent's task: a refused
// call that must not be sent again. Everything else is visible in the console, so errors are only logged at debug level.
func send(ctx context.Context, c *http.Client, target string, r request) (stopped bool) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target+r.path, strings.NewReader(r.body))
	if err != nil {
		slog.Error("building request failed", "err", err)
		return false
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+r.key)
	resp, err := c.Do(httpReq)
	if err != nil {
		slog.Debug("request failed", "path", r.path, "err", err)
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusTooManyRequests && resp.Header.Get("x-should-retry") == "false"
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
