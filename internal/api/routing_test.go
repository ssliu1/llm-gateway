package api_test

import (
	"sync"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/config"

	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

// Two providers in the same priority group share the traffic.
func TestWeightedRoutingSpreadsLoad(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2, samePriority: true})
	for i := 0; i < 100; i++ {
		readAll(t, do("/v1/chat/completions", chatBody, nil))
	}
	a, b := e.mocks[0].Requests(), e.mocks[1].Requests()
	if a+b != 100 || a < 20 || b < 20 {
		t.Fatalf("expected both providers to get a real share, got %d / %d", a, b)
	}
}

// Inside one group a failing member is skipped transparently: every request still succeeds.
func TestSameGroupFailoverIsTransparent(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2, samePriority: true})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	for i := 0; i < 30; i++ {
		resp := do("/v1/chat/completions", chatBody, nil)
		readAll(t, resp)
		if resp.StatusCode != 200 {
			t.Fatalf("request %d failed with %d", i, resp.StatusCode)
		}
	}
}

// Concurrency cap: 2 slots, 6 simultaneous slow requests -> 2 succeed, 4 are rejected with 429; slots come back afterwards.
func TestConcurrencyLimit(t *testing.T) {
	e, do := newEnv(t, setup{maxConc: 2})
	e.mocks[0].SetFaults(mockprovider.Faults{FirstTokenDelayMs: 600})
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := do("/v1/chat/completions", chatBody, nil)
			readAll(t, resp)
			mu.Lock()
			codes[resp.StatusCode]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[200] != 2 || codes[429] != 4 {
		t.Fatalf("codes=%v", codes)
	}
	e.mocks[0].SetFaults(mockprovider.Faults{})
	if r := do("/v1/chat/completions", chatBody, nil); r.StatusCode != 200 {
		t.Fatalf("slots must be released after the requests end, got %d", r.StatusCode)
	}
}

// Changing routes in MySQL and bumping the config version takes effect on a running gateway without a restart.
func TestConfigHotReloadChangesRouting(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2, reload: true})
	provider := func() string {
		resp := do("/v1/chat/completions", chatBody, nil)
		readAll(t, resp)
		return resp.Header.Get("X-Gateway-Provider")
	}
	if p := provider(); p != "mock-0" {
		t.Fatalf("before the change the primary must be mock-0, got %s", p)
	}
	// make provider 2 the primary
	e.db.Exec("UPDATE model_routes SET priority = 5 WHERE provider_id = 1")
	e.db.Exec("UPDATE model_routes SET priority = 0 WHERE provider_id = 2")
	if _, err := config.Bump(t.Context(), e.db, e.rdb); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for provider() != "mock-1" {
		if time.Now().After(deadline) {
			t.Fatal("route change did not take effect")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Passive breaking alone would keep the recovered primary out for 30s; the active probe brings it back within a second.
func TestHealthProbeRestoresRecoveredProvider(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2, health: true})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	for i := 0; i < 30; i++ { // trip the breaker of the primary
		readAll(t, do("/v1/chat/completions", chatBody, nil))
	}
	resp := do("/v1/chat/completions", chatBody, nil)
	readAll(t, resp)
	if resp.Header.Get("X-Gateway-Provider") != "mock-1" {
		t.Fatalf("while the primary is down traffic must use the backup, got %s", resp.Header.Get("X-Gateway-Provider"))
	}
	e.mocks[0].SetFaults(mockprovider.Faults{}) // primary recovers
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp := do("/v1/chat/completions", chatBody, nil)
		readAll(t, resp)
		if resp.Header.Get("X-Gateway-Provider") == "mock-0" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the recovered primary was not brought back by the health probe")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// gw_breaker_state used to be written only when a request used the provider. With one request at the start and none
// after it, the metric stayed at 0 (closed) while the health probes opened the breaker and later let it half-open.
func TestBreakerMetricFollowsHealthProbesWithoutTraffic(t *testing.T) {
	e, do := newEnv(t, setup{health: true})
	readAll(t, do("/v1/chat/completions", chatBody, nil))
	waitForState := func(want string) {
		t.Helper()
		var got []string
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			got = e.metricLines(t, "gw_breaker_state")
			if len(got) == 1 && got[0] == `gw_breaker_state{provider="mock-0"} `+want {
				return
			}
		}
		t.Fatalf("want state %s, got %v", want, got)
	}
	waitForState("0")
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	waitForState("1")
	e.mocks[0].SetFaults(mockprovider.Faults{})
	waitForState("2") // the next request is the trial
	readAll(t, do("/v1/chat/completions", chatBody, nil))
	waitForState("0")
}
