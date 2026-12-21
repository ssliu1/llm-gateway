package billing

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// freezeAged reserves 10 micros for a request and makes the reservation look this old.
func freezeAged(t *testing.T, s *Service, id string, age time.Duration) {
	t.Helper()
	if _, err := s.Freeze(context.Background(), 1, id, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE balance_txns SET created_at = ? WHERE request_id = ?`, time.Now().UTC().Add(-age), id); err != nil {
		t.Fatal(err)
	}
}

func isReleased(t *testing.T, s *Service, id string) bool {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM balance_txns WHERE request_id = ? AND type = 'release'`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func waitReleased(t *testing.T, s *Service, id string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !isReleased(t, s, id); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("reservation %q was not released", id)
		}
	}
}

const threeDays = 72 * time.Hour

// The frequent runs used to check every reservation ever made. Now they leave old ones alone, which the full scan at
// startup covers: a reservation that is already old when the gateway starts is released, one that only appears later
// (it cannot in reality, a new reservation is never old) shows that the runs after that do not look so far back.
func TestReconcilerScansEverythingAtStartupThenOnlyRecent(t *testing.T) {
	s, _ := setupMode(t, "mysql", 1000)
	freezeAged(t, s, "old before start", threeDays)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunReconciler(ctx, 50*time.Millisecond, 10*time.Minute)
	}()
	defer func() { cancel(); <-done }()

	waitReleased(t, s, "old before start")
	freezeAged(t, s, "old after start", threeDays)
	freezeAged(t, s, "recent", time.Hour)
	freezeAged(t, s, "running", time.Minute)
	waitReleased(t, s, "recent")
	time.Sleep(300 * time.Millisecond) // several more runs
	if isReleased(t, s, "old after start") {
		t.Error("a frequent run looked at a reservation older than its window")
	}
	if isReleased(t, s, "running") {
		t.Error("released a reservation that is not stale yet")
	}
}

// The full scan is repeated, so an old open reservation is released without a restart.
func TestReconcilerRepeatsTheFullScan(t *testing.T) {
	s, org := setupMode(t, "mysql", 1000)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	freezeAged(t, s, "first", threeDays)
	go func() {
		defer close(done)
		s.runReconciler(ctx, 20*time.Millisecond, 10*time.Minute, 200*time.Millisecond) // "a day" is 200 ms here
	}()
	defer func() { cancel(); <-done }()
	waitReleased(t, s, "first")
	freezeAged(t, s, "second", threeDays)
	waitReleased(t, s, "second")
	if a, _ := s.Get(context.Background(), org); a.Balance != 1000 || a.Frozen != 0 {
		t.Fatalf("money not returned: %+v", a)
	}
}

// The window is counted from the age at which a reservation is stale, not from now: with a long stream limit that age
// can itself be more than a day, and a window counted from now would then be empty.
func TestRecentWindowStartsAtTheStaleAge(t *testing.T) {
	s, _ := setupMode(t, "mysql", 1000)
	freezeAged(t, s, "just stale", 49*time.Hour)
	freezeAged(t, s, "not stale", 47*time.Hour)
	n, err := s.releaseAll(context.Background(), 48*time.Hour, false)
	if err != nil || n != 1 || !isReleased(t, s, "just stale") {
		t.Fatalf("released=%d err=%v, want only the stale one", n, err)
	}
}

// A full scan happens once a day, so it must not stop after its first batch.
func TestFullScanReleasesMoreThanOneBatch(t *testing.T) {
	s, org := setupMode(t, "mysql", 100_000)
	ctx := context.Background()
	for i := 0; i <= releaseBatch; i++ {
		if _, err := s.Freeze(ctx, org, fmt.Sprintf("r%d", i), 10); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`UPDATE balance_txns SET created_at = ? WHERE type = 'freeze'`, time.Now().UTC().Add(-threeDays)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.releaseAll(ctx, 10*time.Minute, true); err != nil || n != releaseBatch+1 {
		t.Fatalf("released=%d err=%v, want %d", n, err, releaseBatch+1)
	}
	if a, _ := s.Get(ctx, org); a.Balance != 100_000 || a.Frozen != 0 {
		t.Fatalf("money not returned: %+v", a)
	}
}
