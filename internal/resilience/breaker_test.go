package resilience

import (
	"context"
	"sync"
	"testing"
	"time"
)

func newTestBreaker() (*Breaker, *time.Time) {
	now := time.Unix(1000, 0)
	b := NewBreaker(DefaultBreakerConfig())
	b.now = func() time.Time { return now }
	return b, &now
}

func TestOpensOnFailureRatio(t *testing.T) {
	b, _ := newTestBreaker()
	// even if every call fails, do not trip below MinCalls (10)
	for i := 0; i < 9; i++ {
		b.Allow()
		b.Record(false)
	}
	if b.State() != Closed {
		t.Fatal("must not trip with too few calls")
	}
	b.Allow()
	b.Record(false) // the 10th call
	if b.State() != Open || b.Allow() {
		t.Fatal("should trip and reject requests")
	}
}

func TestStaysClosedBelowRatio(t *testing.T) {
	b, _ := newTestBreaker()
	for i := 0; i < 40; i++ {
		b.Allow()
		b.Record(i%4 != 0) // 25% failure ratio
	}
	if b.State() != Closed {
		t.Fatal("a 25% failure ratio must not trip")
	}
}

func TestHalfOpenProbeSuccess(t *testing.T) {
	b, now := newTestBreaker()
	for i := 0; i < 10; i++ {
		b.Allow()
		b.Record(false)
	}
	*now = now.Add(29 * time.Second)
	if b.Allow() {
		t.Fatal("should still reject within 30 seconds")
	}
	*now = now.Add(2 * time.Second)
	if !b.Allow() {
		t.Fatal("after the timeout one probe should be allowed")
	}
	if b.State() != HalfOpen || b.Allow() {
		t.Fatal("only one probe may be in flight while half-open")
	}
	b.Record(true)
	if b.State() != Closed || !b.Allow() {
		t.Fatal("a successful probe should return to closed")
	}
}

func TestHalfOpenProbeFailureReopens(t *testing.T) {
	b, now := newTestBreaker()
	for i := 0; i < 10; i++ {
		b.Allow()
		b.Record(false)
	}
	*now = now.Add(31 * time.Second)
	b.Allow()
	b.Record(false)
	if b.State() != Open {
		t.Fatal("a failed probe should trip again")
	}
	if b.Allow() {
		t.Fatal("after tripping again it should wait another 30 seconds")
	}
}

// State must not say "open" when the next request would be let through: the metric and the console show it.
func TestStateIsHalfOpenOnceTheOpenPeriodIsOver(t *testing.T) {
	b, now := newTestBreaker()
	for i := 0; i < 10; i++ {
		b.Allow()
		b.Record(false)
	}
	*now = now.Add(29 * time.Second)
	if b.State() != Open {
		t.Fatalf("within the open period: got %v, want open", b.State())
	}
	*now = now.Add(time.Second)
	if b.State() != HalfOpen {
		t.Fatalf("after the open period: got %v, want half_open", b.State())
	}
	if !b.Allow() || b.Allow() {
		t.Fatal("looking at the state must not use up the trial slot, and there is only one")
	}
}

func TestReleaseFreesProbe(t *testing.T) {
	b, now := newTestBreaker()
	for i := 0; i < 10; i++ {
		b.Allow()
		b.Record(false)
	}
	*now = now.Add(31 * time.Second)
	b.Allow()
	b.Release()
	if !b.Allow() {
		t.Fatal("after release a new probe should be allowed")
	}
}

func TestConcurrentUse(t *testing.T) {
	b := NewBreaker(DefaultBreakerConfig())
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if b.Allow() {
					b.Record((i+j)%3 != 0)
				}
				b.State()
			}
		}(i)
	}
	wg.Wait() // together with -race this detects data races
}

func TestBackoffBounds(t *testing.T) {
	for a := 0; a < 6; a++ {
		for i := 0; i < 100; i++ {
			d := Backoff(a, 100*time.Millisecond, time.Second)
			if d < 0 || d > time.Second {
				t.Fatalf("backoff out of bounds: %v", d)
			}
		}
	}
}

func TestSleepCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := Sleep(ctx, time.Minute); err == nil || time.Since(start) > time.Second {
		t.Fatal("should return immediately after cancel")
	}
}

func TestBreakerReportsEveryStateChange(t *testing.T) {
	cfg := BreakerConfig{WindowSize: 4, MinCalls: 2, FailureRatio: 0.5, OpenFor: time.Second}
	b := NewBreaker(cfg)
	now := time.Now()
	b.now = func() time.Time { return now }
	var got []string
	b.onChange = func(from, to State) { got = append(got, from.String()+">"+to.String()) }

	b.Allow()
	b.Record(false)
	b.Allow()
	b.Record(false) // trips
	now = now.Add(2 * time.Second)
	b.Allow()      // open -> half-open
	b.Record(true) // half-open -> closed
	want := []string{"closed>open", "open>half_open", "half_open>closed"}
	if len(got) != len(want) {
		t.Fatalf("transitions: got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("transitions: got %v want %v", got, want)
		}
	}
}

// In half-open, a failed health probe means the provider is still down: back to open, and a late result of the
// trial request is ignored. Before, ReportProbe did nothing in half-open.
func TestReportProbeInHalfOpen(t *testing.T) {
	cfg := BreakerConfig{WindowSize: 4, MinCalls: 1, FailureRatio: 0.5, OpenFor: time.Second, TrialTimeout: time.Minute}
	b := NewBreaker(cfg)
	now := time.Now()
	b.now = func() time.Time { return now }
	b.Allow()
	b.Record(false) // open
	now = now.Add(2 * time.Second)
	if !b.Allow() || b.State() != HalfOpen { // this request holds the trial slot
		t.Fatal("setup: expected a half-open trial")
	}
	b.ReportProbe(true)
	if b.State() != HalfOpen || b.Allow() {
		t.Fatal("a good probe leaves the running trial in charge")
	}
	b.ReportProbe(false)
	if b.State() != Open {
		t.Fatalf("a failed probe in half-open must reopen, got %v", b.State())
	}
	b.Record(true) // the trial finishes late: ignored while open
	if b.State() != Open {
		t.Fatal("a late trial result must not close an open breaker")
	}
}

// Safety net: a trial slot that was never returned (a bug on some exit path) is taken back after TrialTimeout, so
// the breaker can never be stuck in half-open for good.
func TestStaleTrialSlotIsReclaimed(t *testing.T) {
	cfg := BreakerConfig{WindowSize: 4, MinCalls: 1, FailureRatio: 0.5, OpenFor: time.Second, TrialTimeout: 10 * time.Second}
	b := NewBreaker(cfg)
	now := time.Now()
	b.now = func() time.Time { return now }
	b.Allow()
	b.Record(false)
	now = now.Add(2 * time.Second)
	b.Allow() // trial taken and never finished
	now = now.Add(5 * time.Second)
	if b.Allow() {
		t.Fatal("the trial is still within TrialTimeout, nobody else may try")
	}
	now = now.Add(6 * time.Second)
	if !b.Allow() {
		t.Fatal("a trial older than TrialTimeout must be reclaimed")
	}
}
