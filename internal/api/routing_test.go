package api_test

import (
	"sync"
	"testing"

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
