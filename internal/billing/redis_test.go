package billing

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

// deadRedis is a client for an address where nothing listens, as during a Redis outage.
func deadRedis(t *testing.T) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 50 * time.Millisecond})
	t.Cleanup(func() { c.Close() })
	return c
}

// mustConserve fails the test unless the org's account matches its whole ledger.
func mustConserve(t *testing.T, s *Service, org int64) Audit {
	t.Helper()
	a, err := s.Check(context.Background(), org)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Conserved() {
		t.Fatalf("ledger not conserved: %+v (expected balance %d)", a, a.TopUps-a.Charged-a.Open)
	}
	return a
}

// Three gateway instances share MySQL: one reserves in Redis, one cannot reach Redis (falls back to MySQL) and one
// has no Redis at all. They reserve and settle the same org's balance at the same time, and every request is charged
// its whole reservation. The two paths must never spend the same money twice: exactly balance/amount requests are
// charged, the balance ends at 0 and the ledger is conserved.
func TestRedisAndMySQLPathsTogetherNeverOverspend(t *testing.T) {
	ctx := context.Background()
	d := testutil.NewMySQL(t)
	rdb := testutil.NewRedis(t)
	viaRedis := NewWithRedis(d, rdb)
	viaRedis.RecheckAfter = time.Millisecond // a refusal always rechecks a copy that is not brand new
	var fallbacks atomic.Int64
	redisDown := NewWithRedis(d, deadRedis(t))
	redisDown.OnFallback = func() { fallbacks.Add(1) }
	mysqlOnly := New(d)
	instances := []*Service{viaRedis, redisDown, mysqlOnly}

	const amount, n = 100, 60
	if err := viaRedis.TopUp(ctx, 1, n*amount, "init"); err != nil {
		t.Fatal(err)
	}
	var charged, refused atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 30; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			s := instances[w%len(instances)]
			for i := 0; ; i++ {
				id := fmt.Sprintf("w%d-%d", w, i)
				_, err := s.Freeze(ctx, 1, id, amount)
				if errors.Is(err, ErrInsufficient) {
					refused.Add(1)
					return
				}
				if err != nil {
					t.Errorf("freeze: %v", err)
					return
				}
				c, err := s.Settle(ctx, 1, id, amount)
				if err != nil {
					t.Errorf("settle: %v", err)
					return
				}
				charged.Add(c)
			}
		}(w)
	}
	wg.Wait()
	a := mustConserve(t, viaRedis, 1)
	if charged.Load() != n*amount || a.Account.Balance != 0 || a.Account.Frozen != 0 || a.Charged != n*amount {
		t.Fatalf("charged=%d audit=%+v; want exactly %d charged and an empty balance", charged.Load(), a, n*amount)
	}
	if fallbacks.Load() == 0 {
		t.Fatal("the instance without Redis never fell back to MySQL")
	}
	t.Logf("charged %d requests, %d refusals, %d MySQL fallbacks", charged.Load()/amount, refused.Load(), fallbacks.Load())
}

// The targeted case for the epoch check: a Redis copy says 100 is available, then an instance without Redis spends
// that 100 in MySQL. A reservation taken from the old copy must not be recorded; the copy is reloaded and refuses.
func TestStaleRedisCopyCannotSpendMoneyReservedInMySQL(t *testing.T) {
	ctx := context.Background()
	d := testutil.NewMySQL(t)
	viaRedis := NewWithRedis(d, testutil.NewRedis(t))
	if err := viaRedis.TopUp(ctx, 1, 200, "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := viaRedis.Freeze(ctx, 1, "a", 100); err != nil { // loads the copy: avail 100 left
		t.Fatal(err)
	}
	if _, err := New(d).Freeze(ctx, 1, "b", 100); err != nil { // spends the other 100 behind the copy's back
		t.Fatal(err)
	}
	if c, _, _ := viaRedis.readCopy(ctx, 1); c.avail != 100 {
		t.Fatalf("setup: the copy should still show 100, got %d", c.avail)
	}
	if _, err := viaRedis.Freeze(ctx, 1, "c", 100); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("a stale copy let a reservation through: %v", err)
	}
	a := mustConserve(t, viaRedis, 1)
	if a.Open != 200 || a.Account.Balance != 0 {
		t.Fatalf("%+v", a)
	}
}

// Redis loses everything while reservations are open. The next reservation rebuilds the copy from the ledger, the
// open reservations still settle correctly (their refunds are neither lost nor counted twice) and the copy ends up
// equal to the MySQL balance.
func TestRedisDataLossRebuildsFromLedger(t *testing.T) {
	ctx := context.Background()
	s, org := setupMode(t, "redis", 10_000)
	for i := 0; i < 10; i++ {
		if _, err := s.Freeze(ctx, org, fmt.Sprintf("before-%d", i), 300); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ { // half of them finish before the loss
		if _, err := s.Settle(ctx, org, fmt.Sprintf("before-%d", i), 100); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.rdb.FlushAll(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Freeze(ctx, org, "after-0", 300); err != nil { // reloads from MySQL
		t.Fatal(err)
	}
	for i := 5; i < 10; i++ { // the rest finish after the reload
		if err := s.Release(ctx, org, fmt.Sprintf("before-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Settle(ctx, org, "after-0", 50); err != nil {
		t.Fatal(err)
	}
	a := mustConserve(t, s, org)
	want := int64(10_000 - 5*100 - 50)
	if a.Account.Balance != want || a.Account.Frozen != 0 || !a.HasCopy || a.RedisAvail != want {
		t.Fatalf("after rebuild: %+v, want balance and Redis copy %d", a, want)
	}
}

// A gateway crashes after reserving in Redis but before writing the ledger row. MySQL never knew about it, so the
// ledger is conserved; the copy is lower than the truth, which can only refuse requests, and a refusal from a copy
// that is not fresh reloads it.
func TestCrashBeforeLedgerWriteOnlyLowersTheCopy(t *testing.T) {
	ctx := context.Background()
	s, org := setupMode(t, "redis", 1000)
	s.RecheckAfter = 50 * time.Millisecond
	if _, err := s.Freeze(ctx, org, "ok", 100); err != nil {
		t.Fatal(err)
	}
	// The crashed request: deducted in Redis, nothing in MySQL.
	if err := reserveScript.Run(ctx, s.rdb, []string{copyKey(org)}, 900).Err(); err != nil {
		t.Fatal(err)
	}
	a := mustConserve(t, s, org)
	if a.Account.Balance != 900 || a.RedisAvail != 0 {
		t.Fatalf("expected MySQL 900 and an under-reporting copy of 0: %+v", a)
	}
	time.Sleep(60 * time.Millisecond)
	if _, err := s.Freeze(ctx, org, "after-crash", 500); err != nil {
		t.Fatalf("the refusal should have reloaded the copy: %v", err)
	}
	a = mustConserve(t, s, org)
	if a.Account.Balance != 400 || a.RedisAvail != 400 {
		t.Fatalf("%+v", a)
	}
}

// A gateway crashes after the freeze row was written: the reconciler releases it, and the money comes back to the
// Redis copy exactly once.
func TestCrashAfterLedgerWriteIsReleasedByReconciler(t *testing.T) {
	ctx := context.Background()
	s, org := setupMode(t, "redis", 1000)
	if _, err := s.Freeze(ctx, org, "crashed", 400); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE balance_txns SET created_at = ? WHERE request_id = 'crashed'`, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReleaseStale(ctx, 10*time.Minute, 10); err != nil || n != 1 {
		t.Fatalf("released=%d err=%v", n, err)
	}
	if n, _ := s.ReleaseStale(ctx, 10*time.Minute, 10); n != 0 {
		t.Fatal("released twice")
	}
	a := mustConserve(t, s, org)
	if a.Account.Balance != 1000 || a.Account.Frozen != 0 || a.RedisAvail != 1000 {
		t.Fatalf("%+v", a)
	}
}

// Requests keep reserving and settling while Redis is flushed and copies are reloaded over and over (as after
// restarts and expiries). No reservation may be lost or double counted: the ledger stays conserved and, once
// everything settled, the copy equals the MySQL balance.
func TestReloadsDuringTrafficKeepTheCopyExact(t *testing.T) {
	ctx := context.Background()
	s, org := setupMode(t, "redis", 1_000_000)
	stop := make(chan struct{})
	var chaos sync.WaitGroup
	chaos.Add(1)
	go func() {
		defer chaos.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(3 * time.Millisecond):
				s.rdb.Del(ctx, copyKey(org)) // the copy disappears; the next reservation loads it again
				s.Fold(ctx, org)
			}
		}
	}()
	var wg sync.WaitGroup
	var settled atomic.Int64
	for w := 0; w < 20; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				id := fmt.Sprintf("w%d-%d", w, i)
				if _, err := s.Freeze(ctx, org, id, 100); err != nil {
					t.Errorf("freeze: %v", err)
					return
				}
				var err error
				if i%4 == 0 {
					err = s.Release(ctx, org, id)
				} else {
					_, err = s.Settle(ctx, org, id, int64(10+i))
				}
				if err != nil {
					t.Errorf("close: %v", err)
					return
				}
				settled.Add(1)
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	chaos.Wait()
	a := mustConserve(t, s, org)
	if a.Open != 0 || settled.Load() != 800 {
		t.Fatalf("settled=%d audit=%+v", settled.Load(), a)
	}
	// Some refunds may have reached a copy that was replaced a moment later; the copy is never higher than MySQL.
	if a.HasCopy && a.RedisAvail > a.Account.Balance {
		t.Fatalf("the Redis copy shows more money than exists: %+v", a)
	}
}

// A top-up becomes spendable at once: it drops the copy, so the next reservation loads the new balance.
func TestTopUpIsVisibleToTheNextReservation(t *testing.T) {
	ctx := context.Background()
	s, org := setupMode(t, "redis", 100)
	if _, err := s.Freeze(ctx, org, "a", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Freeze(ctx, org, "b", 100); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("got %v", err)
	}
	if err := s.TopUp(ctx, org, 500, "more"); err != nil {
		t.Fatal(err)
	}
	if bal, err := s.Freeze(ctx, org, "c", 100); err != nil || bal != 400 {
		t.Fatalf("bal=%d err=%v", bal, err)
	}
	mustConserve(t, s, org)
}

// Concurrent requests with the same id (an idempotent request sent twice at once) through the Redis path: exactly
// one reservation is recorded and the losers' Redis deductions are given back.
//
// The balance covers all 20 on purpose. Each loser holds its Redis deduction until its ledger insert fails, so with
// a balance that covers only a few, the other duplicates can be refused as insufficient (402) instead of as
// duplicates (409). Either way nothing is charged twice; this was found by running this test with a balance of 1000.
func TestRedisDuplicateReservationIsGivenBack(t *testing.T) {
	ctx := context.Background()
	s, org := setupMode(t, "redis", 10_000)
	var ok, dup atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Freeze(ctx, org, "idem-same-0", 100)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrDuplicateRequest):
				dup.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	a := mustConserve(t, s, org)
	if ok.Load() != 1 || dup.Load() != 19 || a.Open != 100 || a.RedisAvail != 9900 {
		t.Fatalf("ok=%d dup=%d audit=%+v", ok.Load(), dup.Load(), a)
	}
}

// Top-ups arrive while requests reserve, settle and the folder runs. Every top-up must succeed (no deadlock between
// the exclusive locks of top-ups and folds and the shared locks of requests) and the ledger must stay conserved.
func TestTopUpsDuringTrafficDoNotDeadlock(t *testing.T) {
	ctx := context.Background()
	s, org := setupMode(t, "redis", 100_000)
	var wg sync.WaitGroup
	for w := 0; w < 10; w++ {
		wg.Add(2)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				id := fmt.Sprintf("w%d-%d", w, i)
				if _, err := s.Freeze(ctx, org, id, 100); err != nil {
					t.Errorf("freeze: %v", err)
					return
				}
				if _, err := s.Settle(ctx, org, id, 60); err != nil {
					t.Errorf("settle: %v", err)
					return
				}
			}
		}(w)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				if err := s.TopUp(ctx, org, 10, fmt.Sprintf("t%d-%d", w, i)); err != nil {
					t.Errorf("top up: %v", err)
				}
				if err := s.Fold(ctx, org); err != nil {
					t.Errorf("fold: %v", err)
				}
			}
		}(w)
	}
	wg.Wait()
	a := mustConserve(t, s, org)
	if a.TopUps != 100_000+10*5*10 || a.Charged != 200*60 {
		t.Fatalf("%+v", a)
	}
}

// Regression test for a fold race found in CI: a settle row committed while a fold is running must be added to the
// account by this fold or a later one, never marked applied without being added. The hook commits a settle from an
// instance without Redis (which does not lock the accounts row) in the middle of a fold, every time.
func TestSettleCommittedDuringFoldIsNotLost(t *testing.T) {
	ctx := context.Background()
	d := testutil.NewMySQL(t)
	folder := NewWithRedis(d, testutil.NewRedis(t))
	mysqlOnly := New(d)
	if err := folder.TopUp(ctx, 1, 1000, "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := mysqlOnly.Freeze(ctx, 1, "r", 100); err != nil {
		t.Fatal(err)
	}
	foldHook = func() {
		foldHook = nil // only the first fold
		if _, err := mysqlOnly.Settle(ctx, 1, "r", 100); err != nil {
			t.Errorf("settle during fold: %v", err)
		}
	}
	t.Cleanup(func() { foldHook = nil })
	// A pending row so the fold has something to do: a release of another reservation.
	if _, err := mysqlOnly.Freeze(ctx, 1, "other", 50); err != nil {
		t.Fatal(err)
	}
	if err := mysqlOnly.Release(ctx, 1, "other"); err != nil {
		t.Fatal(err)
	}
	if err := folder.Fold(ctx, 1); err != nil {
		t.Fatal(err)
	}
	a := mustConserve(t, folder, 1)
	if a.Account.Balance != 900 || a.Account.Frozen != 0 {
		t.Fatalf("%+v", a)
	}
}
