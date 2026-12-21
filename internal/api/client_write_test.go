package api_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/api"
	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

// stopReadingClient sends one API request over a raw connection with a small receive buffer, reads the first bytes
// of the answer and then stops reading without closing the connection: a client that applies back-pressure forever.
func stopReadingClient(t *testing.T, gwURL, body string) {
	t.Helper()
	u, err := url.Parse(gwURL)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.(*net.TCPConn).SetReadBuffer(4096); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", u.Host, testKey, len(body), body)
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Read(make([]byte, 1024)); err != nil {
		t.Fatalf("no answer before the client stopped reading: %v", err)
	}
}

// waitForUsage polls until a usage row exists and returns its status, or fails after the timeout.
func waitForUsage(t *testing.T, e *env, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var status int
		err := e.db.QueryRow("SELECT status FROM usage_events").Scan(&status)
		if err == nil {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("no usage row after %v: the request is still running (%v)", timeout, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// assertSettled checks that the request's reservation was closed by the request itself (one settle, nothing frozen),
// not left for the reconciler.
func assertSettled(t *testing.T, e *env) {
	t.Helper()
	var settles, open int
	e.db.QueryRow("SELECT COUNT(*) FROM balance_txns WHERE type = 'settle'").Scan(&settles)
	e.db.QueryRow(`SELECT COUNT(*) FROM balance_txns f WHERE f.type = 'freeze' AND NOT EXISTS (
		SELECT 1 FROM balance_txns c WHERE c.request_id = f.request_id AND c.type IN ('settle', 'release'))`).Scan(&open)
	// The account row is folded asynchronously (once a second): wait for frozen to reach 0.
	var frozen int64
	for deadline := time.Now().Add(5 * time.Second); ; {
		_, frozen = account(t, e)
		if frozen == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if settles != 1 || open != 0 || frozen != 0 {
		t.Fatalf("settles=%d open reservations=%d frozen=%d, want 1, 0, 0", settles, open, frozen)
	}
}

// Issue #35 regression: a streaming client that keeps the connection open but stops reading used to block the
// relay's write without limit (the server has no WriteTimeout), so the request was never settled and its
// reservation was later released by the reconciler: served for free, as in #24. Now the write fails at
// StreamMaxDuration + ClientWriteTimeout, the request ends (499) and is settled.
func TestStreamClientThatStopsReadingIsEndedAndSettled(t *testing.T) {
	e, _ := newEnv(t, setup{billing: true, balance: 50_000_000, opt: func(o *api.Options) {
		o.StreamMaxDuration = 3 * time.Second
		o.ClientWriteTimeout = time.Second
	}})
	// About 64 MB in 16 KB chunks: far more than the socket buffers between the gateway and the client hold, and big
	// chunks fill them within the first second even under the race detector on a slow CI runner. (With 200-byte
	// chunks a CI run did not fill them before StreamMaxDuration, so the stream ended at its own limit (504) without
	// ever blocking on a write, and the test did not exercise the write deadline.)
	e.mocks[0].SetFaults(mockprovider.Faults{OutputTokens: 4000, StreamChunkPad: 16 << 10})
	t0 := time.Now()
	stopReadingClient(t, e.gw.URL, streamBody)
	status := waitForUsage(t, e, 15*time.Second)
	if took := time.Since(t0); took > 10*time.Second {
		t.Fatalf("request ended after %v, limit 3s + 1s", took)
	}
	// 499, not 504: the relay was blocked writing to the client when the stream's own limit passed, and only the
	// write deadline ended it.
	if status != 499 {
		t.Fatalf("usage status %d, want 499 (the write to the client should have blocked and timed out)", status)
	}
	assertSettled(t, e)
}

// Issue #35 regression for non-streaming replies: the response body is written after the upstream call, and a
// client that stops reading blocked that write without limit too. Now it fails at the write deadline.
func TestNonStreamClientThatStopsReadingIsEndedAndSettled(t *testing.T) {
	e, _ := newEnv(t, setup{billing: true, balance: 50_000_000, opt: func(o *api.Options) {
		o.MaxRetries = 0
		o.NonStreamTimeout = 3 * time.Second
		o.SemanticEmbedTimeout = 100 * time.Millisecond
		o.ClientWriteTimeout = 3 * time.Second
	}})
	// About 9 MB of JSON, more than the socket buffers hold. The first byte must be sent before the write deadline:
	// with 18 MB and a 1 s write timeout, slow CI runners sometimes missed it and the client got no answer at all.
	e.mocks[0].SetFaults(mockprovider.Faults{OutputTokens: 1_500_000})
	t0 := time.Now()
	stopReadingClient(t, e.gw.URL, chatBody)
	status := waitForUsage(t, e, 15*time.Second)
	if took := time.Since(t0); took > 10*time.Second {
		t.Fatalf("request ended after %v, limit 3.1s + 3s", took)
	}
	if status != 499 {
		t.Fatalf("usage status %d, want 499 (client did not take the response)", status)
	}
	assertSettled(t, e)
}

// The write deadline is set on the connection. net/http clears it when a request ends, so a keep-alive connection
// reused after the first request's deadline has passed still works. This guards that assumption.
func TestWriteDeadlineDoesNotLeakToTheNextRequestOnTheConnection(t *testing.T) {
	e, _ := newEnv(t, setup{opt: func(o *api.Options) {
		o.MaxRetries = 0
		o.NonStreamTimeout = 200 * time.Millisecond
		o.SemanticEmbedTimeout = 0
		o.ClientWriteTimeout = 200 * time.Millisecond
	}})
	cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
	send := func() (reused bool) {
		t.Helper()
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused },
		})
		req, _ := http.NewRequestWithContext(ctx, "POST", e.gw.URL+"/v1/chat/completions", strings.NewReader(chatBody))
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if body := readAll(t, resp); resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, body)
		}
		return reused
	}
	send()
	time.Sleep(time.Second) // the first request's write deadline (start + 0.2 s + 0.2 s) is long past
	if !send() {
		t.Fatal("the second request did not reuse the connection, so the test proves nothing")
	}
}
