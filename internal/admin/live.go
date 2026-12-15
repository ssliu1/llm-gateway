package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// liveRecent returns the most recent requests from the in-memory feed, oldest first.
func (s *Server) liveRecent(w http.ResponseWriter, r *http.Request, _ Claims) {
	if s.Live == nil {
		writeErr(w, http.StatusNotFound, "live feed is not enabled")
		return
	}
	writeJSON(w, http.StatusOK, s.Live.Recent(int(clamp(queryInt(r, "limit", 100), 1, 2000))))
}

// liveRequest returns one remembered request with its stage timings.
func (s *Server) liveRequest(w http.ResponseWriter, r *http.Request, _ Claims) {
	if s.Live == nil {
		writeErr(w, http.StatusNotFound, "live feed is not enabled")
		return
	}
	e, ok := s.Live.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "request is no longer in the live buffer")
		return
	}
	writeJSON(w, http.StatusOK, e)
}

// liveStream pushes requests to the console as Server-Sent Events: first a short backlog, then every new request.
// A comment line every 15 seconds keeps proxies from closing an idle connection.
func (s *Server) liveStream(w http.ResponseWriter, r *http.Request, _ Claims) {
	if s.Live == nil {
		writeErr(w, http.StatusNotFound, "live feed is not enabled")
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // tell nginx not to buffer
	w.WriteHeader(http.StatusOK)

	// Subscribe first, then read the backlog, and skip duplicates by sequence number: no request can fall in the gap.
	events, cancel := s.Live.Subscribe()
	defer cancel()
	next := uint64(0)
	send := func(v any, seq uint64) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", seq, b); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	for _, e := range s.Live.Recent(int(clamp(queryInt(r, "backlog", 50), 0, 500))) {
		if !send(e, e.Seq) {
			return
		}
		next = e.Seq + 1
	}
	fl.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.Stopping:
			return
		case e := <-events:
			if e.Seq < next {
				continue
			}
			if !send(e, e.Seq) {
				return
			}
			next = e.Seq + 1
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// meta tells the console which optional features this deployment has.
func (s *Server) meta(w http.ResponseWriter, _ *http.Request, _ Claims) {
	writeJSON(w, http.StatusOK, map[string]any{
		"live":       s.Live != nil,
		"jaeger_url": s.JaegerURL,
		"chaos":      s.ChaosEnabled,
		"demo_key":   s.DemoKey,
	})
}
