// Package shutdown runs the gateway's HTTP server and stops it gracefully, in the order a load balancer
// (for example a Kubernetes Service) needs:
//
//  1. SIGTERM arrives: readiness starts failing at once and keep-alives are switched off, but the server keeps
//     serving, because the load balancer still sends requests until it notices (DrainDelay).
//  2. The listener closes: no new connections. Requests already running, including long SSE streams, may finish
//     (at most Timeout).
//  3. Whatever is still running after Timeout is cut off, and the server waits a little longer (WrapUpWait) for
//     those handlers to run their deferred wrap-up, so reserved balance is settled or released before exit.
package shutdown

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// Options controls the shutdown phases. Zero values switch a phase off: DrainDelay 0 closes the listener right
// away, Timeout 0 cuts running requests right away (no graceful shutdown at all when both are 0).
type Options struct {
	DrainDelay time.Duration // keep serving after readiness fails, so the load balancer can stop routing here
	Timeout    time.Duration // how long running requests may take to finish after the listener is closed
	WrapUpWait time.Duration // after cutting requests off, how long to wait for their handlers to return
}

// Server wraps an http.Server with a readiness endpoint and an in-flight request counter.
type Server struct {
	HTTP *http.Server
	Opt  Options

	draining atomic.Bool
	inflight atomic.Int64
}

// New returns a Server for srv. srv.Handler is wrapped so the server can count running requests.
func New(srv *http.Server, opt Options) *Server {
	s := &Server{HTTP: srv, Opt: opt}
	next := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.inflight.Add(1)
		defer s.inflight.Add(-1)
		next.ServeHTTP(w, r)
	})
	return s
}

// Draining reports whether shutdown has started.
func (s *Server) Draining() bool { return s.draining.Load() }

// InFlight returns the number of requests currently being handled.
func (s *Server) InFlight() int64 { return s.inflight.Load() }

// Ready is the readiness endpoint: 200 while serving, 503 once shutdown has started. It deliberately does not
// check Redis or MySQL. The gateway keeps serving when Redis is down (it falls back to local limits), so
// failing readiness then would take every instance out of the Service at once and turn a degraded gateway into
// an unreachable one. The same applies to MySQL, where a clear 5xx from the gateway is better than no endpoint.
func (s *Server) Ready(w http.ResponseWriter, _ *http.Request) {
	if s.draining.Load() {
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok"))
}

// ListenAndServe listens on s.HTTP.Addr and calls Serve.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.HTTP.Addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

// Serve serves on ln until it fails or ctx is cancelled (the shutdown signal), then shuts down in the three
// phases described in the package comment. It returns nil after a shutdown triggered by ctx.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	errCh := make(chan error, 1)
	go func() {
		slog.Info("gateway started", "addr", ln.Addr().String())
		errCh <- s.HTTP.Serve(ln)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	// Phase 1: fail readiness and keep serving. Keep-alives are switched off so that clients holding an open
	// connection to this instance (which the load balancer can no longer redirect) reconnect after their current
	// request and land on another instance.
	s.draining.Store(true)
	s.HTTP.SetKeepAlivesEnabled(false)
	slog.Info("shutdown signal received, draining", "drain_delay", s.Opt.DrainDelay, "in_flight", s.InFlight())
	time.Sleep(s.Opt.DrainDelay)

	// Phase 2: close the listener and wait for running requests (Shutdown waits until every connection is idle).
	slog.Info("closing listener, waiting for running requests", "timeout", s.Opt.Timeout, "in_flight", s.InFlight())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.Opt.Timeout)
	defer cancel()
	err := s.HTTP.Shutdown(shutdownCtx)
	if err == nil {
		slog.Info("all requests finished, exiting")
		return nil
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		slog.Error("shutting down HTTP server", "err", err)
	}

	// Phase 3: cut off what is still running. Closing the connections cancels each request's context, so the
	// upstream call stops and the handler's deferred wrap-up settles or releases its balance reservation. Wait
	// for that, because exiting now would leave reservations for the reconciler to release minutes later.
	cut := s.InFlight()
	if err := s.HTTP.Close(); err != nil {
		slog.Error("closing HTTP server", "err", err)
	}
	deadline := time.Now().Add(s.Opt.WrapUpWait)
	for s.InFlight() > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	slog.Warn("shutdown timeout reached, running requests were cut off", "cut", cut, "still_running", s.InFlight())
	return nil
}
