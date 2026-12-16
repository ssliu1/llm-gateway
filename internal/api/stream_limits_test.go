package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/api"
	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

// 20-token stream; with the mock at 5 tokens/s it takes about 4 s.
const longStreamBody = `{"model":"chat-default","stream":true,"messages":[{"role":"user","content":"hello"}],"max_tokens":20}`

// Issue #24: the reconciler releases reservations older than a fixed age. A stream that ran longer was released while
// still running, its settlement then failed and it was served for free. Now a stream ends at StreamMaxDuration, and
// the reconciler threshold (StaleAfter) is derived from the longest a request can run, with a margin.
func TestStaleAfterCoversTheLongestRequest(t *testing.T) {
	o := api.DefaultOptions()
	if got := o.StaleAfter(); got != 10*time.Minute {
		t.Fatalf("default StaleAfter = %v, want 10m (docs rely on it)", got)
	}
	for _, d := range []time.Duration{time.Second, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour} {
		o.StreamMaxDuration = d
		l, s := o.LongestRequest(), o.StaleAfter()
		// Issue #35: the time to finish writing to a client that stops reading is part of the bound.
		if l < d+o.ClientWriteTimeout || s < l+time.Minute || s%time.Minute != 0 {
			t.Fatalf("StreamMaxDuration %v: LongestRequest %v, StaleAfter %v", d, l, s)
		}
	}
}

// Issue #24 regression: a stream that would outlive the limit is ended by the gateway at StreamMaxDuration with a
// timeout error event, and the tokens it produced are charged (the reservation is settled, not left for the
// reconciler). The reconciler run with the derived threshold during the stream releases nothing.
func TestStreamEndsAtMaxDurationAndIsCharged(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 5_000_000, opt: func(o *api.Options) {
		o.StreamMaxDuration = time.Second
	}})
	e.mocks[0].SetFaults(mockprovider.Faults{TokensPerSec: 5})
	done := make(chan string, 1)
	var status int
	t0 := time.Now()
	go func() {
		resp := do("/v1/chat/completions", longStreamBody, nil)
		status = resp.StatusCode
		done <- readAll(t, resp)
	}()
	time.Sleep(400 * time.Millisecond)
	if n, err := e.bill.ReleaseStale(context.Background(), e.h.Opt.StaleAfter(), 100); err != nil || n != 0 {
		t.Fatalf("reconciler released %d running reservations (err %v)", n, err)
	}
	body := <-done
	if took := time.Since(t0); took > 3*time.Second {
		t.Fatalf("stream ran %v, limit 1s", took)
	}
	if status != 200 || !strings.Contains(body, `"type":"timeout_error"`) {
		t.Fatalf("status %d, want an error event of type timeout_error at the end:\n%s", status, body)
	}
	time.Sleep(200 * time.Millisecond)
	var st, completion int
	var cost int64
	if err := e.db.QueryRow("SELECT status, completion_tokens, cost_micros FROM usage_events").Scan(&st, &completion, &cost); err != nil {
		t.Fatal(err)
	}
	var settles int
	e.db.QueryRow("SELECT COUNT(*) FROM balance_txns WHERE type = 'settle'").Scan(&settles)
	balance, frozen := account(t, e)
	if st != http.StatusGatewayTimeout || completion == 0 || cost == 0 || settles != 1 || frozen != 0 || balance != 5_000_000-cost {
		t.Fatalf("status=%d completion=%d cost=%d settles=%d balance=%d frozen=%d", st, completion, cost, settles, balance, frozen)
	}
}

// Issue #25 regression: a provider that sends 200 headers and then stalls before the first byte is failed over after
// FirstByteTimeout (before, the request waited until the client gave up), and the stalled attempt is cancelled.
func TestStreamStallAfterHeadersFailsOver(t *testing.T) {
	e, _ := newEnv(t, setup{providers: 2, header: 200 * time.Millisecond, opt: func(o *api.Options) {
		o.FirstByteTimeout = 300 * time.Millisecond
	}})
	e.mocks[0].SetFaults(mockprovider.Faults{StallAfterHeaders: true})
	cl := &http.Client{Timeout: 3 * time.Second}
	req, _ := http.NewRequest("POST", e.gw.URL+"/v1/chat/completions", strings.NewReader(streamBody))
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("no failover: %v", err)
	}
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock-1" || !strings.Contains(body, "[DONE]") {
		t.Fatalf("status=%d provider=%s body=%s", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), body)
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.mocks[0].Active() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the stalled upstream request was not cancelled")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Issue #25: after the first byte, a gap longer than StreamIdleTimeout ends the stream with an upstream error event
// (502 in the usage record) instead of holding the request open.
func TestStreamIdleTimeoutEndsStream(t *testing.T) {
	e, do := newEnv(t, setup{opt: func(o *api.Options) { o.StreamIdleTimeout = 300 * time.Millisecond }})
	e.mocks[0].SetFaults(mockprovider.Faults{TokensPerSec: 1}) // one token per second: gaps of 1 s
	t0 := time.Now()
	resp := do("/v1/chat/completions", longStreamBody, nil)
	body := readAll(t, resp)
	if took := time.Since(t0); took > 3*time.Second {
		t.Fatalf("stream ran %v despite a 300ms idle timeout", took)
	}
	if !strings.Contains(body, "idle timeout") || !strings.Contains(body, `"type":"upstream_error"`) {
		t.Fatalf("want an idle-timeout error event:\n%s", body)
	}
	// The usage row is written asynchronously after the stream ends; on a busy machine that can take longer than
	// usageCount's fixed wait, so poll for it.
	n := 0
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if n = usageCount("WHERE status = 502"); n >= 1 {
			break
		}
	}
	if n != 1 {
		t.Fatalf("usage rows with status 502: %d", n)
	}
}
