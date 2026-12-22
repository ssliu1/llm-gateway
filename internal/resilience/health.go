package resilience

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ssliu1/llm-gateway/internal/config"
)

// Status is the result of the latest health probe of one provider.
type Status struct {
	OK        bool
	Latency   time.Duration
	CheckedAt time.Time
	Err       string
}

// Checker actively probes every enabled provider in the current config snapshot on a fixed interval.
//
// Passive circuit breaking only learns about a problem when real traffic fails, and only learns about recovery by
// risking a real request after OpenFor. Probing adds the missing signal: a dead provider is noticed without user
// traffic, and a recovered one is let back in as soon as a probe succeeds (see Breaker.ReportProbe).
// A probe is a cheap GET /v1/models, so it costs no tokens.
type Checker struct {
	Holder   *config.Holder
	Breakers *Registry
	Client   *http.Client
	Interval time.Duration
	Timeout  time.Duration
	// OnResult is optional; it is called after every probe (used for metrics).
	OnResult func(p *config.Provider, st Status)

	mu     sync.RWMutex
	status map[int64]Status
}

// Run blocks until ctx is cancelled. The first probe round happens immediately.
func (c *Checker) Run(ctx context.Context) {
	c.mu.Lock()
	c.status = map[int64]Status{}
	c.mu.Unlock()
	c.round(ctx)
	t := time.NewTicker(c.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.round(ctx)
		}
	}
}

func (c *Checker) round(ctx context.Context) {
	var wg sync.WaitGroup
	// The provider list is read from the live snapshot every round, so hot-reloaded providers are picked up.
	for _, p := range c.Holder.Load().Providers {
		wg.Add(1)
		go func(p *config.Provider) {
			defer wg.Done()
			st := c.probe(ctx, p)
			c.mu.Lock()
			c.status[p.ID] = st
			c.mu.Unlock()
			c.Breakers.Get(p.ID).ReportProbe(st.OK)
			if c.OnResult != nil {
				c.OnResult(p, st)
			}
		}(p)
	}
	wg.Wait()
}

// probe uses the same failure definition as the breaker: connection error, timeout, 5xx and 429 are failures.
// A 401/403 only means the credential is wrong, the provider itself is up. It is reported in Err, for the console.
func (c *Checker) probe(ctx context.Context, p *config.Provider) Status {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	start := time.Now()
	st := Status{CheckedAt: start}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Endpoint("/v1/models"), nil)
	if err != nil {
		st.Err = err.Error()
		return st
	}
	if p.Kind == "anthropic" {
		req.Header.Set("x-api-key", p.Secret)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else if p.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+p.Secret)
	}
	resp, err := c.Client.Do(req)
	st.Latency = time.Since(start)
	if err != nil {
		st.Err = err.Error()
		return st
	}
	resp.Body.Close()
	st.OK = resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests
	switch {
	case !st.OK:
		st.Err = "status " + http.StatusText(resp.StatusCode)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		st.Err = fmt.Sprintf("the provider refuses the API key (status %d)", resp.StatusCode)
	}
	return st
}

// Statuses returns a copy of the latest probe results by provider id.
func (c *Checker) Statuses() map[int64]Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[int64]Status, len(c.status))
	for k, v := range c.status {
		out[k] = v
	}
	return out
}
