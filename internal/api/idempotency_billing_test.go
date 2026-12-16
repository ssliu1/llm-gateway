package api_test

import (
	"context"
	"sync"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

// balanceModes runs a test with each way of reserving balance. The idempotency guarantee must hold in all of them:
// with Redis reservations, when the Redis reservation falls back to MySQL, and with MySQL only.
func balanceModes(t *testing.T, test func(t *testing.T, mode string)) {
	for _, mode := range []string{"redis", "redis-down", "mysql"} {
		t.Run(mode, func(t *testing.T) { test(t, mode) })
	}
}

// settled returns how many requests were charged and the org's balance.
func settled(t *testing.T, e *env) (charges int, balance int64) {
	t.Helper()
	e.db.QueryRow("SELECT COUNT(*) FROM balance_txns WHERE type = 'settle'").Scan(&charges)
	acc, err := e.bill.Get(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return charges, acc.Balance
}

// With Redis unavailable the idempotency store cannot help. Two requests with the same Idempotency-Key, sent at the
// same time, must still reach the upstream once and be charged once: the billing id is derived from the key, so the
// second balance reservation collides with the first.
func TestIdempotencyWithoutRedisConcurrent(t *testing.T) {
	balanceModes(t, func(t *testing.T, mode string) {
		e, do := newEnv(t, setup{idemDown: true, billing: true, balance: 10_000_000, balanceMode: mode})
		e.mocks[0].SetFaults(mockprovider.Faults{FirstTokenDelayMs: 300})
		var wg sync.WaitGroup
		var mu sync.Mutex
		codes := map[int]int{}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp := do("/v1/chat/completions", chatBody, map[string]string{"Idempotency-Key": "same-key"})
				readAll(t, resp)
				mu.Lock()
				codes[resp.StatusCode]++
				mu.Unlock()
			}()
		}
		wg.Wait()
		charges, _ := settled(t, e)
		if e.mocks[0].Requests() != 1 || charges != 1 || codes[200] != 1 || codes[409] != 1 {
			t.Fatalf("upstream calls=%d charges=%d codes=%v (want 1 call, 1 charge, one 200 and one 409)", e.mocks[0].Requests(), charges, codes)
		}
	})
}

// The same, one request after the other: the retry is refused before the upstream is called.
func TestIdempotencyWithoutRedisSequential(t *testing.T) {
	balanceModes(t, func(t *testing.T, mode string) {
		e, do := newEnv(t, setup{idemDown: true, billing: true, balance: 10_000_000, balanceMode: mode})
		first := do("/v1/chat/completions", chatBody, map[string]string{"Idempotency-Key": "retry-key"})
		readAll(t, first)
		_, afterFirst := settled(t, e)
		second := do("/v1/chat/completions", chatBody, map[string]string{"Idempotency-Key": "retry-key"})
		body := readAll(t, second)
		charges, afterSecond := settled(t, e)
		if first.StatusCode != 200 || second.StatusCode != 409 {
			t.Fatalf("statuses: first=%d second=%d body=%s", first.StatusCode, second.StatusCode, body)
		}
		if e.mocks[0].Requests() != 1 || charges != 1 || afterSecond != afterFirst {
			t.Fatalf("upstream calls=%d charges=%d balance %d -> %d", e.mocks[0].Requests(), charges, afterFirst, afterSecond)
		}
		// A different key is a different request and goes through.
		other := do("/v1/chat/completions", chatBody, map[string]string{"Idempotency-Key": "another-key"})
		readAll(t, other)
		if other.StatusCode != 200 || e.mocks[0].Requests() != 2 {
			t.Fatalf("a new key must be served: %d calls=%d", other.StatusCode, e.mocks[0].Requests())
		}
	})
}

// A failed attempt is not charged (its reservation is released), so a retry with the same key must still be allowed,
// as it is when Redis works. It is charged once.
func TestIdempotencyRetryAfterFailedAttempt(t *testing.T) {
	balanceModes(t, func(t *testing.T, mode string) {
		e, do := newEnv(t, setup{idemDown: true, billing: true, balance: 10_000_000, balanceMode: mode})
		e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
		failed := do("/v1/chat/completions", chatBody, map[string]string{"Idempotency-Key": "flaky"})
		readAll(t, failed)
		e.mocks[0].SetFaults(mockprovider.Faults{})
		retry := do("/v1/chat/completions", chatBody, map[string]string{"Idempotency-Key": "flaky"})
		body := readAll(t, retry)
		charges, _ := settled(t, e)
		if failed.StatusCode < 500 || retry.StatusCode != 200 || charges != 1 {
			t.Fatalf("failed=%d retry=%d charges=%d body=%s", failed.StatusCode, retry.StatusCode, charges, body)
		}
	})
}
