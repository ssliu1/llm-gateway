package resilience

import "testing"

// A hanging provider produces no failed calls, so consecutive failed probes must open the breaker on their own,
// even when the call window is full of old successes.
func TestConsecutiveProbeFailuresOpenBreaker(t *testing.T) {
	cfg := DefaultBreakerConfig()
	b := NewBreaker(cfg)
	for i := 0; i < cfg.WindowSize; i++ {
		b.Record(true) // window full of successes: the ratio rule alone would need many more failures
	}
	b.ReportProbe(false)
	b.ReportProbe(false)
	if b.State() != Closed {
		t.Fatal("two failed probes must not open the breaker yet")
	}
	b.ReportProbe(false)
	if b.State() != Open {
		t.Fatalf("three consecutive failed probes must open the breaker, state=%v", b.State())
	}
}

func TestSuccessfulProbeResetsTheConsecutiveCount(t *testing.T) {
	b := NewBreaker(DefaultBreakerConfig())
	for i := 0; i < 20; i++ {
		b.Record(true)
	}
	b.ReportProbe(false)
	b.ReportProbe(false)
	b.ReportProbe(true) // a blip, not an outage
	b.ReportProbe(false)
	b.ReportProbe(false)
	if b.State() != Closed {
		t.Fatal("failures separated by a success are not consecutive")
	}
}

func TestProbeRuleCanBeDisabled(t *testing.T) {
	cfg := DefaultBreakerConfig()
	cfg.ProbeFailuresToOpen = 0
	b := NewBreaker(cfg)
	for i := 0; i < 20; i++ {
		b.Record(true)
	}
	for i := 0; i < 5; i++ {
		b.ReportProbe(false)
	}
	if b.State() != Closed {
		t.Fatal("with the rule disabled only the window ratio applies")
	}
}
