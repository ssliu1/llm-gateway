package api_test

import (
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
