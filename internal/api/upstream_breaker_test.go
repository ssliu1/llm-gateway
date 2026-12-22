package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/observability"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/resilience"
)

// slowBodyServer answers with headers and the start of a body, then stops sending until the request goes away:
// the response headers arrive in time, the body never completes.
func slowBodyServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"choices":`))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// testOpenFor is how long the breakers of these tests stay open. Long enough to look at an open one in between.
const testOpenFor = 100 * time.Millisecond

// breakerEnv is the smallest handler that can run callUpstream against one provider.
func breakerEnv(t *testing.T, url string, nonStreamTimeout time.Duration) (*Handler, *config.Snapshot, []config.Route, *resilience.Breaker) {
	t.Helper()
	cfg := resilience.BreakerConfig{WindowSize: 2, MinCalls: 1, FailureRatio: 0.5, OpenFor: testOpenFor}
	reg := resilience.NewRegistry(cfg)
	opt := DefaultOptions()
	opt.MaxRetries, opt.NonStreamTimeout = 0, nonStreamTimeout
	h := &Handler{Breakers: reg, Metrics: observability.NewMetrics(), HTTP: providers.NewHTTPClient(5 * time.Second), Opt: opt}
	snap := &config.Snapshot{Providers: map[int64]*config.Provider{1: {ID: 1, Name: "slow", Kind: "mock", BaseURL: url, Enabled: true}}}
	routes := []config.Route{{ProviderID: 1, UpstreamModel: "m", Weight: 1}}
	return h, snap, routes, reg.Get(1)
}

// tripToHalfOpen opens the breaker and waits until the next Allow will turn it half-open.
func tripToHalfOpen(t *testing.T, br *resilience.Breaker) {
	t.Helper()
	br.Allow()
	br.Record(false)
	if br.State() != resilience.Open {
		t.Fatalf("setup: breaker should be open, is %v", br.State())
	}
	time.Sleep(testOpenFor + 10*time.Millisecond)
}

var testBody = providers.ChatBody{"messages": []byte(`[{"role":"user","content":"hi"}]`)}

// The half-open trial request gets its headers but the body read times out. The attempt failed, so the breaker must
// go back to OPEN. Before the fix the timeout was mistaken for a client cancellation: nothing was recorded, the
// trial slot was never returned and the breaker rejected every request until a restart.
func TestHalfOpenTrialBodyTimeoutReopensBreaker(t *testing.T) {
	h, snap, routes, br := breakerEnv(t, slowBodyServer(t).URL, 100*time.Millisecond)
	tripToHalfOpen(t, br)

	_, fail := h.callUpstream(context.Background(), slog.Default(), snap, "/v1/chat/completions", routes, testBody, false)
	if fail == nil || fail.clientGone {
		t.Fatalf("expected an upstream failure, got %+v", fail)
	}
	if st := br.State(); st != resilience.Open {
		t.Fatalf("a failed trial must reopen the breaker, state is %v", st)
	}
	time.Sleep(testOpenFor + 10*time.Millisecond)
	if !br.Allow() {
		t.Fatal("after the open period a new trial must be allowed, the breaker is stuck")
	}
}

// In the closed state a non-streaming attempt that times out while reading the body is a provider failure.
func TestNonStreamTimeoutCountsAsFailureWhenClosed(t *testing.T) {
	h, snap, routes, br := breakerEnv(t, slowBodyServer(t).URL, 100*time.Millisecond)
	h.callUpstream(context.Background(), slog.Default(), snap, "/v1/chat/completions", routes, testBody, false)
	if st := br.State(); st != resilience.Open {
		t.Fatalf("one failure with MinCalls=1 must open the breaker; the timeout was not counted, state %v", st)
	}
}

// The client goes away while the half-open trial is reading the body: that says nothing about the provider, so the
// breaker stays half-open, but the trial slot must be returned so the next request can try.
func TestClientDisconnectReleasesTrialSlot(t *testing.T) {
	h, snap, routes, br := breakerEnv(t, slowBodyServer(t).URL, 5*time.Second)
	tripToHalfOpen(t, br)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, fail := h.callUpstream(ctx, slog.Default(), snap, "/v1/chat/completions", routes, testBody, false)
	if fail == nil || !fail.clientGone {
		t.Fatalf("expected clientGone, got %+v", fail)
	}
	if st := br.State(); st != resilience.HalfOpen {
		t.Fatalf("a client disconnect must not change the state, got %v", st)
	}
	if !br.Allow() {
		t.Fatal("the trial slot was not released")
	}
}
