// Package resilience contains the circuit breaker and retry backoff.
package resilience

import (
	"context"
	"math/rand"
	"sync"
	"time"
)

// State is the circuit breaker state.
type State int

const (
	Closed   State = iota // normal, requests pass
	Open                  // tripped: reject immediately
	HalfOpen              // half-open: allow a single probe request
)

// String returns the state name used in metrics and logs.
func (s State) String() string {
	return [...]string{"closed", "open", "half_open"}[s]
}

// BreakerConfig holds the breaker parameters. Defaults come from the design doc: trip at >= 50% failures over the last 20 calls, half-open after 30 seconds.
type BreakerConfig struct {
	WindowSize   int           // how many recent calls to track
	MinCalls     int           // minimum calls in the window before judging, to avoid "one failure = 100%"
	FailureRatio float64       // failure ratio threshold
	OpenFor      time.Duration // how long to stay open before going half-open

	// ProbeFailuresToOpen opens a closed breaker after this many consecutive failed active health probes, whatever the
	// call window says. 0 disables the rule. Why it exists: a provider that hangs produces no failed *calls* (the clients
	// give up first and a client cancellation is not counted against the provider), so the window never fills with
	// failures. A load test with a hanging provider showed no failover at all for the whole outage; see loadtest/results.md.
	ProbeFailuresToOpen int

	// TrialTimeout is how long a half-open trial request may hold the single trial slot. Every exit path of a call
	// returns the slot (Record or Release); this is the safety net in case one ever does not, so the breaker cannot
	// stay half-open for good. It must be longer than the longest upstream attempt (120 s for non-streaming calls).
	// 0 disables it.
	TrialTimeout time.Duration
}

// DefaultBreakerConfig returns the production thresholds.
func DefaultBreakerConfig() BreakerConfig {
	return BreakerConfig{WindowSize: 20, MinCalls: 10, FailureRatio: 0.5, OpenFor: 30 * time.Second, ProbeFailuresToOpen: 3,
		TrialTimeout: 3 * time.Minute}
}

// Breaker is a hand-written circuit breaker state machine:
//
//	CLOSED --(window failure ratio reached)--> OPEN --(OpenFor elapsed)--> HALF_OPEN
//	HALF_OPEN --(probe succeeds)--> CLOSED; HALF_OPEN --(probe fails)--> OPEN
//
// It lives locally in each gateway instance (as the design doc specifies): no Redis dependency and every instance decides on its own.
// The cost is slightly different trip times across instances; the gain is no extra network call on the request path.
type Breaker struct {
	cfg BreakerConfig
	now func() time.Time // injectable so tests can use a fake clock

	mu       sync.Mutex
	state    State
	ring     []bool // ring buffer, true means failure
	pos      int
	count    int // number of valid records currently in the window
	failures int
	openedAt time.Time
	probing  bool      // whether a probe request is in flight while half-open
	trialAt  time.Time // when the current trial request took the slot

	probeFails int // consecutive failed active probes while closed

	// onChange, if set, is called with every state change while b.mu is held, so it must return quickly and must
	// not call back into the breaker. The console uses it to keep a log of breaker transitions.
	onChange func(from, to State)
}

// setState changes the state and reports the change. The caller holds b.mu.
func (b *Breaker) setState(to State) {
	from := b.state
	b.state = to
	if from != to && b.onChange != nil {
		b.onChange(from, to)
	}
}

// NewBreaker returns a closed breaker.
func NewBreaker(cfg BreakerConfig) *Breaker {
	return &Breaker{cfg: cfg, now: time.Now, ring: make([]bool, cfg.WindowSize)}
}

// Allow asks whether a request may be sent. When it returns true the caller must later call either Record or Release.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		if b.now().Sub(b.openedAt) < b.cfg.OpenFor {
			return false
		}
		b.setState(HalfOpen)
		b.probing, b.trialAt = true, b.now() // this request is the probe
		return true
	case HalfOpen:
		if b.probing && (b.cfg.TrialTimeout <= 0 || b.now().Sub(b.trialAt) < b.cfg.TrialTimeout) {
			return false // a probe is already in flight, others must wait
		}
		b.probing, b.trialAt = true, b.now() // free slot, or a stale one taken back (see TrialTimeout)
		return true
	}
	return true
}

// Record records the outcome of one call.
func (b *Breaker) Record(success bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case HalfOpen:
		b.probing = false
		if success {
			b.toClosed()
		} else {
			b.toOpen()
		}
		return
	case Open:
		return // no normal requests happen while open; ignore late results
	}
	b.recordClosed(success)
}

// recordClosed writes one result into the ring window and trips the breaker when the failure ratio is reached.
// The caller holds b.mu and the state is Closed.
func (b *Breaker) recordClosed(success bool) {
	if b.count == len(b.ring) && b.ring[b.pos] {
		b.failures-- // the old record about to be overwritten was a failure, subtract it first
	}
	b.ring[b.pos] = !success
	if !success {
		b.failures++
	}
	b.pos = (b.pos + 1) % len(b.ring)
	if b.count < len(b.ring) {
		b.count++
	}
	if b.count >= b.cfg.MinCalls && float64(b.failures)/float64(b.count) >= b.cfg.FailureRatio {
		b.toOpen()
	}
}

// ReportProbe feeds the result of an active health check into the breaker (see Checker).
//   - Open and the probe succeeded: move to half-open now instead of waiting out the rest of OpenFor, so the next real
//     request acts as the trial request. This is what makes recovery faster than purely passive breaking.
//   - Open and the probe failed: restart the open period, the provider is still down.
//   - Closed and the probe failed: count it as a failure in the window, and open at once after ProbeFailuresToOpen
//     consecutive failed probes.
//   - Half-open and the probe failed: the provider is still down, so open again. A trial request that is still
//     running finishes later and its result is ignored (Record does nothing while open).
//   - Half-open and the probe succeeded: nothing; the trial request decides. A stuck trial is handled by TrialTimeout.
func (b *Breaker) ReportProbe(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		if ok {
			b.setState(HalfOpen)
			b.probing = false
		} else {
			b.openedAt = b.now()
		}
	case HalfOpen:
		if !ok {
			b.toOpen()
		}
	case Closed:
		if ok {
			b.probeFails = 0
			return
		}
		b.recordClosed(false)
		b.probeFails++
		if b.state == Closed && b.cfg.ProbeFailuresToOpen > 0 && b.probeFails >= b.cfg.ProbeFailuresToOpen {
			b.toOpen()
		}
	}
}

// Release means this call counts as neither success nor failure (e.g. the client cancelled); it only returns the half-open probe slot.
func (b *Breaker) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == HalfOpen {
		b.probing = false
	}
}

// State returns the current state. An open breaker whose open period is over counts as half-open: the next request will
// be let through as the trial, even though the change itself only happens when that request arrives.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == Open && b.now().Sub(b.openedAt) >= b.cfg.OpenFor {
		return HalfOpen
	}
	return b.state
}

func (b *Breaker) toOpen() {
	b.probeFails = 0
	b.setState(Open)
	b.openedAt = b.now()
	b.probing = false
}

func (b *Breaker) toClosed() {
	b.setState(Closed)
	b.pos, b.count, b.failures = 0, 0, 0
	for i := range b.ring {
		b.ring[i] = false
	}
}

// Backoff returns the wait before retry number attempt (attempt starts at 0):
// exponential growth plus full jitter (random within [0, cap]), so many requests do not retry at the same instant and flatten the provider.
func Backoff(attempt int, base, max time.Duration) time.Duration {
	d := base << uint(attempt)
	if d > max || d <= 0 {
		d = max
	}
	return time.Duration(rand.Int63n(int64(d) + 1))
}

// Sleep waits for d but returns an error immediately when ctx is cancelled (e.g. client disconnected), so a backoff never holds a goroutine pointlessly.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
