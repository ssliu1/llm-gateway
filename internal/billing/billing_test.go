package billing

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func TestPriceCostRoundsUp(t *testing.T) {
	p := Price{InputPerMtok: 500_000, CachedInputPerMtok: 10_000, OutputPerMtok: 1_500_000}
	cases := []struct {
		in, cached, out int
		want            int64
	}{
		{0, 0, 0, 0},
		{1_000_000, 0, 0, 500_000},
		{0, 0, 1_000_000, 1_500_000},
		{1, 0, 0, 1},          // 0.5 micro rounds up to 1
		{1000, 0, 1000, 2000}, // 1000*0.5 + 1000*1.5 = 2000 micros
		{3, 0, 3, 6},          // 1.5 + 4.5 = 6 micros exactly
		{1, 0, 1, 2},          // 0.5 + 1.5 = 2 micros exactly
		{1000, 1000, 0, 10},   // all input cached: 1000*0.01
		{1000, 900, 100, 209}, // 100*0.5 + 900*0.01 + 100*1.5
		{1, 1, 0, 1},          // 0.01 micro rounds up to 1
	}
	for _, c := range cases {
		if got := p.Cost(c.in, c.cached, c.out); got != c.want {
			t.Errorf("Cost(%d,%d,%d)=%d want %d", c.in, c.cached, c.out, got, c.want)
		}
	}
}

// modes are the two ways a gateway reserves balance: in MySQL only, or in Redis with MySQL as the record.
var modes = []string{"mysql", "redis"}

// newService returns a billing service of the given mode on a fresh database (and a flushed Redis).
func newService(t *testing.T, mode string) *Service {
	t.Helper()
	d := testutil.NewMySQL(t)
	if mode == "redis" {
		return NewWithRedis(d, testutil.NewRedis(t))
	}
	return New(d)
}

func setupMode(t *testing.T, mode string, balance int64) (*Service, int64) {
	t.Helper()
	s := newService(t, mode)
	if err := s.TopUp(context.Background(), 1, balance, "init"); err != nil {
		t.Fatal(err)
	}
	return s, 1
}

// forEachMode runs a test once per reservation mode; setup inside it creates the service for that mode.
func forEachMode(t *testing.T, test func(t *testing.T, setup func(t *testing.T, balance int64) (*Service, int64))) {
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			test(t, func(t *testing.T, balance int64) (*Service, int64) { return setupMode(t, mode, balance) })
		})
	}
}

func TestTopUpIdempotentByRef(t *testing.T) {
	forEachMode(t, func(t *testing.T, setup func(t *testing.T, balance int64) (*Service, int64)) {
		s, org := setup(t, 1000)
		s.TopUp(context.Background(), org, 1000, "init") // same ref again
		a, _ := s.Get(context.Background(), org)
		if a.Balance != 1000 {
			t.Fatalf("duplicate top-up must be ignored, balance=%d", a.Balance)
		}
		if err := s.TopUp(context.Background(), org, 0, "x"); err == nil {
			t.Fatal("non-positive amount must be rejected")
		}
	})
}

// The core guarantee: balance covers exactly 5 reservations, 100 concurrent requests -> exactly 5 succeed.
func TestFreezeConcurrentNeverOverspends(t *testing.T) {
	forEachMode(t, func(t *testing.T, setup func(t *testing.T, balance int64) (*Service, int64)) {
		s, org := setup(t, 500)
		ctx := context.Background()
		var ok, insufficient int64
		var wg sync.WaitGroup
		for i := 0; i < 100; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, err := s.Freeze(ctx, org, fmt.Sprintf("req-%d", i), 100)
				switch {
				case err == nil:
					atomic.AddInt64(&ok, 1)
				case errors.Is(err, ErrInsufficient):
					atomic.AddInt64(&insufficient, 1)
				default:
					t.Errorf("unexpected error: %v", err)
				}
			}(i)
		}
		wg.Wait()
		a, _ := s.Get(ctx, org)
		if ok != 5 || insufficient != 95 || a.Balance != 0 || a.Frozen != 500 {
			t.Fatalf("ok=%d insufficient=%d account=%+v", ok, insufficient, a)
		}
	})
}

func TestFreezeWithoutAccountIsInsufficient(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			s := newService(t, mode)
			if _, err := s.Freeze(context.Background(), 42, "r", 1); !errors.Is(err, ErrInsufficient) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestSettleRefundsAndIsIdempotent(t *testing.T) {
	forEachMode(t, func(t *testing.T, setup func(t *testing.T, balance int64) (*Service, int64)) {
		s, org := setup(t, 1000)
		ctx := context.Background()
		bal, err := s.Freeze(ctx, org, "r1", 400)
		if err != nil || bal != 600 {
			t.Fatalf("bal=%d err=%v", bal, err)
		}
		charged, err := s.Settle(ctx, org, "r1", 150)
		if err != nil || charged != 150 {
			t.Fatalf("charged=%d err=%v", charged, err)
		}
		a, _ := s.Get(ctx, org)
		if a.Balance != 850 || a.Frozen != 0 {
			t.Fatalf("after settle %+v", a)
		}
		// Settling the same request again must not change anything.
		if _, err := s.Settle(ctx, org, "r1", 150); !errors.Is(err, ErrAlreadyClosed) {
			t.Fatalf("second settle: %v", err)
		}
		if a2, _ := s.Get(ctx, org); a2 != a {
			t.Fatalf("balance changed by duplicate settle: %+v -> %+v", a, a2)
		}
		if _, err := s.Settle(ctx, org, "never-frozen", 1); !errors.Is(err, ErrNoFreeze) {
			t.Fatalf("expected ErrNoFreeze, got %v", err)
		}
	})
}

func TestSettleCostClampedToReservation(t *testing.T) {
	forEachMode(t, func(t *testing.T, setup func(t *testing.T, balance int64) (*Service, int64)) {
		s, org := setup(t, 1000)
		ctx := context.Background()
		s.Freeze(ctx, org, "r1", 100)
		charged, err := s.Settle(ctx, org, "r1", 500) // actual cost exceeds the reservation
		if err != nil || charged != 100 {
			t.Fatalf("charged=%d err=%v", charged, err)
		}
		if a, _ := s.Get(ctx, org); a.Balance != 900 || a.Frozen != 0 {
			t.Fatalf("%+v", a)
		}
	})
}

func TestReleaseStaleReturnsFrozenMoney(t *testing.T) {
	forEachMode(t, func(t *testing.T, setup func(t *testing.T, balance int64) (*Service, int64)) {
		s, org := setup(t, 1000)
		ctx := context.Background()
		s.Freeze(ctx, org, "old", 300)
		s.Freeze(ctx, org, "fresh", 200)
		s.Freeze(ctx, org, "done", 100)
		s.Settle(ctx, org, "done", 100)
		// make "old" look an hour old
		if _, err := s.db.Exec(`UPDATE balance_txns SET created_at = ? WHERE request_id = 'old'`, time.Now().UTC().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		n, err := s.ReleaseStale(ctx, 10*time.Minute, 100)
		if err != nil || n != 1 {
			t.Fatalf("released=%d err=%v", n, err)
		}
		a, _ := s.Get(ctx, org)
		if a.Balance != 1000-200-100 || a.Frozen != 200 {
			t.Fatalf("%+v", a)
		}
		// A late settle for the released request must be refused.
		if _, err := s.Settle(ctx, org, "old", 300); !errors.Is(err, ErrAlreadyClosed) {
			t.Fatalf("late settle: %v", err)
		}
	})
}

// Settle and reconciliation racing on the same reservations: whichever wins, money must be conserved.
func TestSettleVersusReleaseRaceConservesMoney(t *testing.T) {
	forEachMode(t, func(t *testing.T, setup func(t *testing.T, balance int64) (*Service, int64)) {
		s, org := setup(t, 10_000)
		ctx := context.Background()
		const n = 50
		for i := 0; i < n; i++ {
			if _, err := s.Freeze(ctx, org, fmt.Sprintf("r%d", i), 100); err != nil {
				t.Fatal(err)
			}
		}
		s.db.Exec(`UPDATE balance_txns SET created_at = ? WHERE type = 'freeze'`, time.Now().UTC().Add(-time.Hour))

		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				s.Settle(ctx, org, fmt.Sprintf("r%d", i), 40)
			}(i)
		}
		for j := 0; j < 5; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.ReleaseStale(ctx, time.Minute, 100)
			}()
		}
		wg.Wait()

		a, _ := s.Get(ctx, org)
		var settled int64
		s.db.QueryRow(`SELECT COALESCE(SUM(amount_micros),0) FROM balance_txns WHERE type='settle'`).Scan(&settled)
		if a.Frozen != 0 || a.Balance+settled != 10_000 {
			t.Fatalf("money not conserved: account=%+v settledSum=%d", a, settled)
		}
		// every request is closed exactly once
		var closed int
		s.db.QueryRow(`SELECT COUNT(*) FROM balance_txns WHERE type IN ('settle','release')`).Scan(&closed)
		if closed != n {
			t.Fatalf("closed=%d want %d", closed, n)
		}
	})
}

// A second reservation under the same request id is refused and leaves the balance untouched; released attempts
// are counted by prefix.
func TestFreezeDuplicateRequestIDAndReleasedAttempts(t *testing.T) {
	forEachMode(t, func(t *testing.T, setup func(t *testing.T, balance int64) (*Service, int64)) {
		ctx := context.Background()
		s, org := setup(t, 1000)
		if _, err := s.Freeze(ctx, org, "idem-x-0", 100); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Freeze(ctx, org, "idem-x-0", 100); !errors.Is(err, ErrDuplicateRequest) {
			t.Fatalf("expected ErrDuplicateRequest, got %v", err)
		}
		acc, _ := s.Get(ctx, org)
		if acc.Balance != 900 || acc.Frozen != 100 {
			t.Fatalf("the refused reservation must not move money: %+v", acc)
		}
		if n, _ := s.ReleasedAttempts(ctx, "idem-x-"); n != 0 {
			t.Fatalf("nothing released yet, got %d", n)
		}
		if err := s.Release(ctx, org, "idem-x-0"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Freeze(ctx, org, "idem-y-0", 100); err != nil { // another request, must not be counted
			t.Fatal(err)
		}
		s.Release(ctx, org, "idem-y-0")
		if n, _ := s.ReleasedAttempts(ctx, "idem-x-"); n != 1 {
			t.Fatalf("one released attempt expected, got %d", n)
		}
	})
}
