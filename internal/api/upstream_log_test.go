package api

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/resilience"
)

// A provider cuts the first connection and answers the second. The client gets a normal answer, so the log is the only
// place that keeps the cut. In a run with a real provider an outage of about half a minute left no line at all.
func TestFailedAttemptIsLoggedEvenIfARetrySucceeds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			panic(http.ErrAbortHandler) // closes the connection without an answer
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()
	h, snap, routes, _ := breakerEnv(t, srv.URL, 5*time.Second)
	h.Breakers = resilience.NewRegistry(resilience.DefaultBreakerConfig()) // one failure must not open it, or there is no retry
	h.Opt.MaxRetries, h.Opt.RetryBase, h.Opt.RetryMax = 1, time.Millisecond, time.Millisecond

	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil)).With("request_id", "req_1")
	up, fail := h.callUpstream(context.Background(), log, snap, epChat.path, routes, testBody, false)
	if fail != nil {
		t.Fatalf("the second attempt should have succeeded: %+v", fail)
	}
	up.cancel()

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("want one log line for one failed attempt, got %d:\n%s", len(lines), out.String())
	}
	for _, want := range []string{`"level":"WARN"`, `"request_id":"req_1"`, `"provider":"`, `"attempt":1`, `EOF`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("the log line has no %s:\n%s", want, lines[0])
		}
	}
}
