package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/resilience"
)

// countingServer always gives the same answer and counts the requests it gets.
func countingServer(t *testing.T, status int, body string) (url string, hits *atomic.Int32) {
	t.Helper()
	hits = new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, hits
}

// An unsendable request that takes the half-open trial slot must give it back and leave the state alone. It is
// answered at once: the backoff here is far longer than the time the request has.
func TestUnsendableRequestReleasesTrialSlot(t *testing.T) {
	url, hits := countingServer(t, 200, `{}`)
	h, snap, routes, br := breakerEnv(t, url, 5*time.Second)
	snap.Providers[1].Kind = "anthropic"
	h.Opt.MaxRetries, h.Opt.RetryBase, h.Opt.RetryMax = 2, time.Hour, time.Hour
	tripToHalfOpen(t, br)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, fail := h.callUpstream(ctx, slog.Default(), snap, "/v1/embeddings", routes, testBody, false)
	if fail == nil || fail.status != http.StatusBadRequest || fail.code != "endpoint_not_supported" {
		t.Fatalf("want 400 endpoint_not_supported, got %+v", fail)
	}
	if st := br.State(); st != resilience.HalfOpen {
		t.Errorf("the state must stay half-open, got %v", st)
	}
	if !br.Allow() {
		t.Error("the trial slot was not given back")
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the provider got %d requests, want none", n)
	}
}

// An alias with an Anthropic route (tried first) and an OpenAI route. Embeddings can only go to the second one.
func TestUnsendableRequestUsesAnotherRoute(t *testing.T) {
	for name, tc := range map[string]struct {
		status    int  // answer of the OpenAI provider
		open      bool // its breaker is open
		wantFail  int  // status for the caller, 0 for success
		wantCalls int32
	}{
		"other route works":                  {status: 200, wantCalls: 1},
		"other route fails: not a 400":       {status: 503, wantFail: 502, wantCalls: 1},
		"other route blocked: worth a retry": {status: 200, open: true, wantFail: 503},
	} {
		t.Run(name, func(t *testing.T) {
			url, hits := countingServer(t, tc.status, `{"data":[]}`)
			h, snap, _, anthropic := breakerEnv(t, "http://127.0.0.1:1", 5*time.Second) // MaxRetries is 0
			snap.Providers[1].Kind = "anthropic"
			snap.Providers[2] = &config.Provider{ID: 2, Name: "openai", Kind: "mock", BaseURL: url, Enabled: true}
			routes := []config.Route{{ProviderID: 1, UpstreamModel: "a"}, {ProviderID: 2, UpstreamModel: "b"}}
			if tc.open {
				h.Breakers = resilience.NewRegistry(resilience.BreakerConfig{WindowSize: 2, MinCalls: 1, FailureRatio: 0.5, OpenFor: time.Hour})
				anthropic = h.Breakers.Get(1)
				h.Breakers.Get(2).Record(false)
			}

			ok, fail := h.callUpstream(context.Background(), slog.Default(), snap, "/v1/embeddings", routes, testBody, false)
			if tc.wantFail == 0 && (ok == nil || ok.prov.ID != 2) {
				t.Fatalf("want an answer from provider 2, got failure %+v", fail)
			}
			if tc.wantFail != 0 && (fail == nil || fail.status != tc.wantFail) {
				t.Fatalf("want status %d, got %+v", tc.wantFail, fail)
			}
			if n := hits.Load(); n != tc.wantCalls {
				t.Errorf("the OpenAI provider got %d calls, want %d", n, tc.wantCalls)
			}
			if st := anthropic.State(); st != resilience.Closed {
				t.Errorf("breaker of the Anthropic provider: %v, want closed", st)
			}
			if routes[0].ProviderID != 1 || routes[1].ProviderID != 2 {
				t.Errorf("the caller's routes were changed: %+v", routes)
			}
		})
	}
}

// Everything that goes wrong after the request was sent is still the provider's failure, a broken answer included.
func TestAnthropicProviderFailuresStillCount(t *testing.T) {
	broken, _ := countingServer(t, 200, "this is not JSON")
	down, _ := countingServer(t, 503, "{}")
	limited, _ := countingServer(t, 429, "{}")
	for name, url := range map[string]string{
		"answer cannot be converted": broken,
		"503":                        down,
		"429":                        limited,
		"no connection":              "http://127.0.0.1:1",
		"timeout":                    slowBodyServer(t).URL,
	} {
		t.Run(name, func(t *testing.T) {
			h, snap, routes, br := breakerEnv(t, url, 200*time.Millisecond)
			snap.Providers[1].Kind = "anthropic"
			_, fail := h.callUpstream(context.Background(), slog.Default(), snap, epChat.path, routes, testBody, false)
			if fail == nil || fail.status != http.StatusBadGateway {
				t.Fatalf("want 502, got %+v", fail)
			}
			if br.State() == resilience.Closed { // it opens after one failure here
				t.Error("the failure was not counted")
			}
		})
	}
}
