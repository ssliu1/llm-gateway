package livefeed

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestRingKeepsOnlyTheNewestEvents(t *testing.T) {
	f := New(3)
	for i := 0; i < 5; i++ {
		f.Publish(Event{RequestID: fmt.Sprint("r", i)})
	}
	got := f.Recent(0)
	if len(got) != 3 || got[0].RequestID != "r2" || got[2].RequestID != "r4" {
		t.Fatalf("expected r2..r4 oldest first, got %+v", got)
	}
	if got[0].Seq != 2 || got[2].Seq != 4 {
		t.Fatalf("sequence numbers must keep counting: %+v", got)
	}
	if last := f.Recent(2); len(last) != 2 || last[0].RequestID != "r3" {
		t.Fatalf("Recent(2): %+v", last)
	}
	if _, ok := f.Get("r1"); ok {
		t.Fatal("r1 was overwritten and must not be found")
	}
	if e, ok := f.Get("r4"); !ok || e.Seq != 4 {
		t.Fatalf("r4 must be found: %+v %v", e, ok)
	}
}

func TestSubscribersReceiveNewEventsAndSlowOnesAreDropped(t *testing.T) {
	f := New(10)
	ch, cancel := f.Subscribe()
	f.Publish(Event{RequestID: "a"})
	if e := <-ch; e.RequestID != "a" {
		t.Fatalf("got %+v", e)
	}
	// A subscriber that never reads must not block Publish.
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			f.Publish(Event{RequestID: "x"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Publish blocked on a slow subscriber")
	}
	cancel()
	f.Publish(Event{RequestID: "after-cancel"}) // must not panic or deliver
}

func TestConcurrentPublishAndRead(t *testing.T) {
	f := New(50)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				f.Publish(Event{RequestID: "r", Time: time.Now()})
				f.Recent(10)
				f.Get("r")
				f.ProviderStats(time.Minute, time.Now())
			}
		}()
	}
	wg.Wait()
	if got := len(f.Recent(0)); got != 50 {
		t.Fatalf("expected a full ring, got %d", got)
	}
}

func TestProviderStatsCountsOnlyTheWindow(t *testing.T) {
	f := New(10)
	now := time.Now()
	f.Publish(Event{Provider: "old", Time: now.Add(-time.Hour), Status: 200})
	f.Publish(Event{Provider: "a", Time: now.Add(-5 * time.Second), Status: 200})
	f.Publish(Event{Provider: "a", Time: now.Add(-3 * time.Second), Status: 502})
	f.Publish(Event{Provider: "b", Time: now.Add(-1 * time.Second), Status: 200})
	f.Publish(Event{Provider: "b", Time: now, Status: 429})
	s := f.ProviderStats(time.Minute, now)
	if s["b"].Errors != 0 || s["b"].ClientErrors != 1 {
		t.Fatalf("a 4xx is a client error, not an upstream error: %+v", s["b"])
	}
	if s["a"].Requests != 2 || s["a"].Errors != 1 || s["b"].Requests != 2 {
		t.Fatalf("stats: %+v", s)
	}
	if _, ok := s["old"]; ok {
		t.Fatal("events outside the window must not be counted")
	}
}

func TestBreakerEventsKeepTheLastOnes(t *testing.T) {
	f := New(1)
	for i := 0; i < maxBreakerEvents+5; i++ {
		f.RecordBreaker(BreakerEvent{ProviderID: int64(i), From: "closed", To: "open"})
	}
	got := f.BreakerEvents()
	if len(got) != maxBreakerEvents || got[0].ProviderID != 5 || got[len(got)-1].ProviderID != int64(maxBreakerEvents+4) {
		t.Fatalf("expected the newest %d events in order, got %d starting at %d", maxBreakerEvents, len(got), got[0].ProviderID)
	}
}

func TestTimelineBucketsOldestFirst(t *testing.T) {
	f := New(20)
	now := time.Now()
	f.Publish(Event{Provider: "a", Time: now.Add(-25 * time.Second)})
	f.Publish(Event{Provider: "a", Time: now.Add(-4 * time.Second)})
	f.Publish(Event{Provider: "a", Time: now.Add(-1 * time.Second)})
	f.Publish(Event{Provider: "b", Time: now})
	tl := f.Timeline(10*time.Second, 3, now)
	if got := tl["a"]; len(got) != 3 || got[0] != 1 || got[1] != 0 || got[2] != 2 {
		t.Fatalf("a: %v", got)
	}
	if got := tl["b"]; got[2] != 1 {
		t.Fatalf("b: %v", got)
	}
}
