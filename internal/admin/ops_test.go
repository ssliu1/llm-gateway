package admin

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/livefeed"
	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

func TestChaosIsDisabledByDefault(t *testing.T) {
	e := newEnv(t)
	if st := e.call("GET", "/admin/api/chaos", nil, nil, true); st != 404 {
		t.Fatalf("chaos list must be hidden when disabled: %d", st)
	}
	if st := e.call("POST", "/admin/api/chaos/faults", map[string]any{"base_url": "http://x", "faults": map[string]any{"down": true}}, nil, true); st != 404 {
		t.Fatalf("chaos inject must be refused when disabled: %d", st)
	}
	var meta struct {
		Chaos   bool
		DemoKey string `json:"demo_key"`
	}
	e.call("GET", "/admin/api/meta", nil, &meta, true)
	if meta.Chaos || meta.DemoKey != "" {
		t.Fatalf("meta must not offer chaos or a demo key by default: %+v", meta)
	}
	e.srv.DemoKey = "sk-demo"
	e.call("GET", "/admin/api/meta", nil, &meta, true)
	if meta.DemoKey != "sk-demo" {
		t.Fatalf("demo key missing: %+v", meta)
	}
}

func TestChaosInjectsFaultsIntoMockProviderOnly(t *testing.T) {
	e := newEnv(t)
	e.srv.ChaosEnabled = true
	mock := mockprovider.New()
	ms := httptest.NewServer(mock.Handler())
	t.Cleanup(ms.Close)
	e.srv.DB.Exec(`INSERT INTO providers (name, kind, base_url) VALUES ('mock-x', 'mock', ?), ('real', 'openai_compat', 'http://example.invalid')`, ms.URL)

	var targets []chaosTarget
	if st := e.call("GET", "/admin/api/chaos", nil, &targets, true); st != 200 || len(targets) != 1 {
		t.Fatalf("only mock providers are targets: %d %+v", st, targets)
	}
	if !targets[0].Reachable || targets[0].Providers[0] != "mock-x" || targets[0].Faults == nil || targets[0].Faults.Down {
		t.Fatalf("target: %+v", targets[0])
	}

	body := map[string]any{"base_url": ms.URL, "faults": map[string]any{"down": true}}
	if st := e.call("POST", "/admin/api/chaos/faults", body, nil, true); st != 200 {
		t.Fatalf("inject: %d", st)
	}
	e.call("GET", "/admin/api/chaos", nil, &targets, true)
	if !targets[0].Faults.Down {
		t.Fatalf("the mock provider must now be down: %+v", targets[0].Faults)
	}
	// An all-zero body clears every fault.
	e.call("POST", "/admin/api/chaos/faults", map[string]any{"base_url": ms.URL, "faults": map[string]any{}}, nil, true)
	e.call("GET", "/admin/api/chaos", nil, &targets, true)
	if targets[0].Faults.Down {
		t.Fatal("faults must be cleared")
	}

	// SSRF guard: addresses that are not a registered mock provider are refused.
	for _, bad := range []string{"http://example.invalid", "http://127.0.0.1:1", ""} {
		if st := e.call("POST", "/admin/api/chaos/faults", map[string]any{"base_url": bad, "faults": map[string]any{"down": true}}, nil, true); st != 400 {
			t.Fatalf("base_url %q must be rejected, got %d", bad, st)
		}
	}
	var n int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action = 'chaos.inject'`).Scan(&n)
	if n != 2 {
		t.Fatalf("every injection must be audited, got %d", n)
	}
}

func TestTopologyShowsProvidersAndRecentTraffic(t *testing.T) {
	e := newEnv(t)
	e.srv.Live = livefeed.New(50)
	e.srv.DB.Exec(`INSERT INTO providers (name, kind, base_url) VALUES ('mock-a', 'mock', 'http://a'), ('mock-b', 'mock', 'http://b')`)
	e.srv.DB.Exec(`INSERT INTO providers (name, kind, base_url, enabled) VALUES ('off', 'mock', 'http://c', 0)`)
	now := time.Now()
	// events are published in time order, oldest first
	e.srv.Live.Publish(livefeed.Event{Provider: "mock-b", Time: now.Add(-30 * time.Second), Status: 200})
	for i := 0; i < 10; i++ {
		e.srv.Live.Publish(livefeed.Event{Provider: "mock-a", Time: now, Status: 200})
	}
	e.srv.Live.Publish(livefeed.Event{Provider: "mock-a", Time: now, Status: 502})
	e.srv.Live.Publish(livefeed.Event{Provider: "none", Time: now, Status: 401}) // client error: not an upstream failure
	e.srv.Live.RecordBreaker(livefeed.BreakerEvent{Time: now, ProviderID: 1, From: "closed", To: "open"})
	e.srv.Live.Publish(livefeed.Event{Provider: "cache", Time: now, Status: 200})

	var topo struct {
		Providers []topologyProvider
		Cache     struct {
			Requests int `json:"requests_60s"`
		}
		Gateway struct {
			Requests     int `json:"requests_60s"`
			Errors       int `json:"errors_60s"`
			ClientErrors int `json:"client_errors_60s"`
		}
		BreakerEvents []struct{ Provider, From, To string } `json:"breaker_events"`
	}
	if st := e.call("GET", "/admin/api/topology", nil, &topo, true); st != 200 {
		t.Fatalf("topology: %d", st)
	}
	if len(topo.Providers) != 2 {
		t.Fatalf("disabled providers must not be drawn: %+v", topo.Providers)
	}
	a, b := topo.Providers[0], topo.Providers[1]
	if a.Name != "mock-a" || a.Requests60s != 11 || a.Errors60s != 1 || a.RPS5s != 11.0/5 || a.Breaker != "closed" {
		t.Fatalf("mock-a: %+v", a)
	}
	if b.Requests60s != 1 || b.RPS5s != 0 {
		t.Fatalf("mock-b has only an older request: %+v", b)
	}
	if len(topo.BreakerEvents) != 1 || topo.BreakerEvents[0].Provider != "mock-a" || topo.BreakerEvents[0].To != "open" {
		t.Fatalf("breaker log: %+v", topo.BreakerEvents)
	}
	if topo.Cache.Requests != 1 || topo.Gateway.Requests != 14 || topo.Gateway.Errors != 1 || topo.Gateway.ClientErrors != 1 {
		t.Fatalf("cache/gateway: %+v %+v", topo.Cache, topo.Gateway)
	}
}
