package shutdown

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// streamHandler sends n SSE events, one every gap, and records whether its deferred wrap-up ran.
func streamHandler(n int, gap time.Duration, wrappedUp *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer wrappedUp.Store(true)
		fl := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < n; i++ {
			if _, err := io.WriteString(w, "data: x\n\n"); err != nil {
				return
			}
			fl.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(gap):
			}
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}
}

// start runs a Server with the given handler and options on a random port. It returns the base URL, the server,
// the function that sends the shutdown signal and a channel that receives Serve's result.
func start(t *testing.T, h http.Handler, opt Options) (string, *Server, context.CancelFunc, chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s := New(&http.Server{Handler: mux}, opt)
	mux.HandleFunc("GET /readyz", s.Ready)
	mux.Handle("/", h)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()
	t.Cleanup(cancel)
	return "http://" + ln.Addr().String(), s, cancel, done
}

// waitFor polls cond until it is true or a second has passed.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func status(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// During the drain delay readiness fails, but normal requests are still served (the load balancer may still send
// some), and their responses tell the client to close the connection.
func TestReadinessFailsAndServingContinuesDuringDrain(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hi")) })
	base, s, stop, done := start(t, ok, Options{DrainDelay: 300 * time.Millisecond, Timeout: time.Second})

	if got := status(t, base+"/readyz"); got != 200 {
		t.Fatalf("readyz before shutdown = %d, want 200", got)
	}
	stop()
	waitFor(t, "draining", s.Draining)

	if got := status(t, base+"/readyz"); got != http.StatusServiceUnavailable {
		t.Fatalf("readyz while draining = %d, want 503", got)
	}
	resp, err := http.Get(base + "/work")
	if err != nil {
		t.Fatalf("request during drain delay failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || !resp.Close {
		t.Fatalf("during drain: status %d, Connection: close = %v; want 200 and true", resp.StatusCode, resp.Close)
	}
	if err := <-done; err != nil {
		t.Fatalf("Serve returned %v", err)
	}
}

// A stream that started before the signal is allowed to finish, while new connections are refused once the
// listener is closed.
func TestRunningStreamFinishesAndNewConnectionsAreRefused(t *testing.T) {
	var wrappedUp atomic.Bool
	base, s, stop, done := start(t, streamHandler(10, 50*time.Millisecond, &wrappedUp), Options{Timeout: 5 * time.Second})

	resp, err := http.Get(base + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	stop()
	waitFor(t, "draining", s.Draining)
	time.Sleep(50 * time.Millisecond) // DrainDelay is 0: the listener closes right after the signal

	if _, err := net.DialTimeout("tcp", strings.TrimPrefix(base, "http://"), 200*time.Millisecond); err == nil {
		t.Fatal("new connection accepted after the listener should have been closed")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("stream was cut: %v", err)
	}
	if !strings.HasSuffix(string(body), "data: [DONE]\n\n") {
		t.Fatalf("stream incomplete: %q", body)
	}
	if err := <-done; err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if !wrappedUp.Load() {
		t.Fatal("handler wrap-up did not run before Serve returned")
	}
}

// A stream longer than Timeout is cut off, and Serve returns only after the handler's deferred wrap-up ran.
func TestStreamCutAfterTimeoutRunsWrapUpBeforeExit(t *testing.T) {
	var wrappedUp atomic.Bool
	opt := Options{Timeout: 200 * time.Millisecond, WrapUpWait: 2 * time.Second}
	base, s, stop, done := start(t, streamHandler(1000, 50*time.Millisecond, &wrappedUp), opt)

	resp, err := http.Get(base + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	bufio.NewReader(resp.Body).ReadString('\n') // the stream has started
	began := time.Now()
	stop()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after the timeout")
	}
	if took := time.Since(began); took < opt.Timeout {
		t.Fatalf("Serve returned after %v, before the %v timeout", took, opt.Timeout)
	}
	if !wrappedUp.Load() || s.InFlight() != 0 {
		t.Fatalf("wrap-up ran = %v, in flight = %d; want true and 0", wrappedUp.Load(), s.InFlight())
	}
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("expected the cut stream to end with an error")
	}
}

// With every phase switched off (the "no graceful shutdown" setting) running streams are cut at once.
func TestZeroOptionsCutImmediately(t *testing.T) {
	var wrappedUp atomic.Bool
	base, _, stop, done := start(t, streamHandler(1000, 50*time.Millisecond, &wrappedUp), Options{WrapUpWait: time.Second})

	resp, err := http.Get(base + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	bufio.NewReader(resp.Body).ReadString('\n')
	began := time.Now()
	stop()
	if err := <-done; err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if took := time.Since(began); took > 500*time.Millisecond {
		t.Fatalf("shutdown took %v, want immediate", took)
	}
	if !wrappedUp.Load() {
		t.Fatal("wrap-up did not run")
	}
}

// Many concurrent requests during shutdown: the in-flight counter must end at zero (run with -race).
func TestConcurrentRequestsDuringShutdown(t *testing.T) {
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		w.Write([]byte("ok"))
	})
	base, s, stop, done := start(t, slow, Options{DrainDelay: 100 * time.Millisecond, Timeout: 2 * time.Second})

	var okCount atomic.Int64
	finished := make(chan struct{})
	for i := 0; i < 50; i++ {
		go func() {
			defer func() { finished <- struct{}{} }()
			if resp, err := http.Get(base + "/work"); err == nil {
				resp.Body.Close()
				okCount.Add(1)
			}
		}()
	}
	time.Sleep(10 * time.Millisecond)
	stop()
	for i := 0; i < 50; i++ {
		<-finished
	}
	if err := <-done; err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if okCount.Load() != 50 {
		t.Fatalf("%d of 50 requests succeeded; all started before the listener closed", okCount.Load())
	}
	if s.InFlight() != 0 {
		t.Fatalf("in flight after shutdown = %d", s.InFlight())
	}
}
