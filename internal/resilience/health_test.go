package resilience

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/config"
)

func newChecker(t *testing.T, status *atomic.Int32, openFor time.Duration) (*Checker, *Breaker) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(srv.Close)
	cfg := DefaultBreakerConfig()
	cfg.OpenFor = openFor
	reg := NewRegistry(cfg)
	holder := config.NewHolder(&config.Snapshot{Providers: map[int64]*config.Provider{
		1: {ID: 1, Name: "p1", Kind: "openai_compat", BaseURL: srv.URL, Enabled: true},
	}})
	c := &Checker{Holder: holder, Breakers: reg, Client: srv.Client(), Interval: 30 * time.Millisecond, Timeout: time.Second}
	return c, reg.Get(1)
}

func trip(b *Breaker) {
	for i := 0; i < 10; i++ {
		b.Allow()
		b.Record(false)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A healthy probe lets an open breaker go half-open long before OpenFor (30s) would have.
func TestProbeSuccessReopensEarly(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	c, b := newChecker(t, &status, 30*time.Second)
	trip(b)
	if b.State() != Open {
		t.Fatal("setup: breaker should be open")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, "breaker to go half-open", func() bool { return b.State() == HalfOpen })
	if !b.Allow() {
		t.Fatal("half-open must allow the trial request")
	}
	b.Record(true)
	if b.State() != Closed {
		t.Fatal("a successful trial request must close the breaker")
	}
	if st := c.Statuses()[1]; !st.OK {
		t.Fatalf("status should be OK: %+v", st)
	}
}

// While probes keep failing the breaker must stay open, even after OpenFor has passed.
func TestFailingProbeKeepsBreakerOpen(t *testing.T) {
	var status atomic.Int32
	status.Store(503)
	c, b := newChecker(t, &status, 100*time.Millisecond)
	trip(b)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	time.Sleep(500 * time.Millisecond) // five times OpenFor
	if b.Allow() {
		t.Fatal("breaker must stay open while the provider keeps failing probes")
	}
	waitFor(t, "probe status to report failure", func() bool { st := c.Statuses()[1]; return !st.OK && st.Err != "" })

	status.Store(200) // the provider recovers
	waitFor(t, "breaker to recover", func() bool { return b.State() == HalfOpen })
}

func TestProbeTreats401AsUpAnd429AsDown(t *testing.T) {
	var status atomic.Int32
	status.Store(401)
	c, _ := newChecker(t, &status, time.Second)
	p := c.Holder.Load().Providers[1]
	if st := c.probe(context.Background(), p); !st.OK || !strings.Contains(st.Err, "401") {
		t.Fatalf("401 means the provider is up but refuses the key: %+v", st)
	}
	status.Store(429)
	if st := c.probe(context.Background(), p); st.OK {
		t.Fatalf("429 counts as a failure: %+v", st)
	}
}

func TestReportProbeFailureFeedsWindowWhenClosed(t *testing.T) {
	b := NewBreaker(DefaultBreakerConfig())
	for i := 0; i < 10; i++ {
		b.ReportProbe(false)
	}
	if b.State() != Open {
		t.Fatal("repeated failed probes must trip a closed breaker")
	}
}
