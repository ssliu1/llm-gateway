// Package livefeed keeps the most recent requests in a fixed-size in-memory ring buffer and streams new ones to
// subscribers. It powers the console's Live Traffic page, the request detail drawer and the topology view.
// Nothing is persisted: after a restart the feed starts empty, and the durable record stays in usage_events.
package livefeed

import (
	"sync"
	"time"
)

// Stage is the timing of one pipeline stage of a request, relative to the start of the request.
type Stage struct {
	Name    string  `json:"name"`
	StartMs float64 `json:"start_ms"`
	DurMs   float64 `json:"dur_ms"`
}

// Event is one finished request as the console shows it.
type Event struct {
	Seq              uint64    `json:"seq"`
	Time             time.Time `json:"time"`
	RequestID        string    `json:"request_id"`
	TraceID          string    `json:"trace_id,omitempty"`
	KeyID            int64     `json:"key_id"`
	KeyPrefix        string    `json:"key_prefix"`
	OrgID            int64     `json:"org_id"`
	Model            string    `json:"model"`
	Provider         string    `json:"provider"` // "cache" for cache hits, "none" when no provider was reached
	UpstreamModel    string    `json:"upstream_model,omitempty"`
	Status           int       `json:"status"`
	ErrorCode        string    `json:"error_code,omitempty"`
	Cached           bool      `json:"cached"`
	Stream           bool      `json:"stream"`
	LatencyMs        int       `json:"latency_ms"`
	TTFTMs           int       `json:"ttft_ms"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	CostMicros       int64     `json:"cost_micros"`
	Stages           []Stage   `json:"stages"`
}

// Failed reports whether the request ended in an error from the client's point of view.
func (e Event) Failed() bool { return e.Status >= 400 }

// Feed is a ring buffer with fan-out to subscribers. It is safe for concurrent use.
type Feed struct {
	mu   sync.Mutex
	buf  []Event // ring storage; the newest event is at (next-1) % len(buf)
	next uint64  // sequence number of the next event; also the number of events ever published
	subs map[chan Event]struct{}
}

// New returns a feed that remembers the last size events.
func New(size int) *Feed {
	if size < 1 {
		size = 1
	}
	return &Feed{buf: make([]Event, size), subs: map[chan Event]struct{}{}}
}

// Publish stores the event and hands it to every subscriber. A subscriber that cannot keep up misses events
// instead of slowing down the request path.
func (f *Feed) Publish(e Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e.Seq = f.next
	f.buf[f.next%uint64(len(f.buf))] = e
	f.next++
	for ch := range f.subs {
		select {
		case ch <- e:
		default: // slow consumer: drop
		}
	}
}

// Recent returns up to n events, oldest first.
func (f *Feed) Recent(n int) []Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := int(min(f.next, uint64(len(f.buf))))
	if n > 0 && n < count {
		count = n
	}
	out := make([]Event, 0, count)
	for i := f.next - uint64(count); i < f.next; i++ {
		out = append(out, f.buf[i%uint64(len(f.buf))])
	}
	return out
}

// Get finds a remembered request by id.
func (f *Feed) Get(requestID string) (Event, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := min(f.next, uint64(len(f.buf)))
	for i := uint64(0); i < count; i++ {
		e := f.buf[(f.next-1-i)%uint64(len(f.buf))]
		if e.RequestID == requestID {
			return e, true
		}
	}
	return Event{}, false
}

// Subscribe returns a channel of new events and a function that unsubscribes.
func (f *Feed) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 256)
	f.mu.Lock()
	f.subs[ch] = struct{}{}
	f.mu.Unlock()
	return ch, func() {
		f.mu.Lock()
		delete(f.subs, ch)
		f.mu.Unlock()
	}
}

// ProviderStat is the traffic one provider received in a time window.
type ProviderStat struct {
	Requests int `json:"requests"`
	Errors   int `json:"errors"`
}

// ProviderStats counts requests per provider name over the last window, newest first, stopping at the first
// event that is older than the window.
func (f *Feed) ProviderStats(window time.Duration, now time.Time) map[string]ProviderStat {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]ProviderStat{}
	count := min(f.next, uint64(len(f.buf)))
	for i := uint64(0); i < count; i++ {
		e := f.buf[(f.next-1-i)%uint64(len(f.buf))]
		if now.Sub(e.Time) > window {
			break
		}
		s := out[e.Provider]
		s.Requests++
		if e.Failed() {
			s.Errors++
		}
		out[e.Provider] = s
	}
	return out
}
