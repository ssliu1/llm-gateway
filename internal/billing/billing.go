// Package billing owns the prepaid balances: reservations before a request, settlement after it, top-ups and the
// reconciliation of reservations that were never closed.
//
// MySQL is the source of truth. Every money movement is a row in the balance_txns ledger, and accounts holds the
// balance and the reserved (frozen) amount per organization. Two details keep one busy organization from serializing
// on its accounts row:
//
//   - Reservations are checked and deducted in a Redis copy of the balance by a Lua script (see redis.go). The ledger
//     row is still written before the upstream call, but it does not touch the accounts row.
//   - Settle and release rows are written to the ledger only. A folder (fold.go) adds unapplied ledger rows to the
//     accounts row in batches, about once a second.
//
// When Redis cannot be used, reservations fall back to a conditional UPDATE in MySQL (mysql.go).
package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

var (
	// ErrInsufficient means the org balance cannot cover the reservation.
	ErrInsufficient = errors.New("insufficient balance")
	// ErrAlreadyClosed means the reservation was already settled or released (duplicate settle is a no-op).
	ErrAlreadyClosed = errors.New("reservation already settled or released")
	// ErrNoFreeze means there is no reservation for the request.
	ErrNoFreeze = errors.New("no reservation for request")
	// ErrDuplicateRequest means a reservation with this request id already exists. With idempotent requests this is
	// how a repeated request is caught when the Redis idempotency check is not available.
	ErrDuplicateRequest = errors.New("a reservation for this request id already exists")
)

// Service owns all balance changes.
type Service struct {
	db  *sql.DB
	rdb redis.UniversalClient // nil: every reservation is made in MySQL

	// OnFallback, if set, is called when a reservation is made in MySQL because Redis could not be used.
	OnFallback func()
	// CopyTTL is how long a Redis copy of a balance lives before it is loaded again from MySQL.
	CopyTTL time.Duration
	// RecheckAfter: when a copy older than this says the balance is insufficient, it is loaded again once before the
	// request is refused, so a copy that is lower than the truth (see redis.go) cannot refuse requests for long.
	RecheckAfter time.Duration
}

// New returns a billing service that reserves balance in MySQL only.
func New(db *sql.DB) *Service { return &Service{db: db} }

// NewWithRedis returns a billing service that reserves balance in Redis and falls back to MySQL when Redis fails.
func NewWithRedis(db *sql.DB, rdb redis.UniversalClient) *Service {
	return &Service{db: db, rdb: rdb, CopyTTL: 10 * time.Minute, RecheckAfter: 5 * time.Second}
}

// TopUp adds money to an org account (manual credit; there is no online payment).
// ref makes the credit idempotent: repeating the same ref does nothing the second time.
func (s *Service) TopUp(ctx context.Context, orgID, amount int64, ref string) error {
	if amount <= 0 {
		return fmt.Errorf("top up amount must be positive, got %d", amount)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin top up: %w", err)
	}
	defer tx.Rollback()
	// Creates the row if needed and takes the exclusive lock in one step. INSERT IGNORE would take a shared lock on an
	// existing row, and upgrading it to exclusive below could deadlock with a fold or another top-up.
	if _, err := tx.ExecContext(ctx, `INSERT INTO accounts (org_id) VALUES (?) ON DUPLICATE KEY UPDATE org_id = org_id`, orgID); err != nil {
		return fmt.Errorf("create account: %w", err)
	}
	if err := lockAndFold(ctx, tx, orgID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO balance_txns (org_id, request_id, type, amount_micros, applied) VALUES (?, ?, 'topup', ?, 1)`,
		orgID, "topup-"+ref, amount); err != nil {
		if isDuplicate(err) {
			return nil // already credited
		}
		return fmt.Errorf("insert top up ledger row: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE accounts SET balance_micros = balance_micros + ? WHERE org_id = ?`, amount, orgID); err != nil {
		return fmt.Errorf("credit account: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit top up: %w", err)
	}
	// The Redis copy does not have the new money: drop it so the next reservation loads the balance again.
	s.dropCopy(ctx, orgID)
	return nil
}

// Freeze reserves amount for a request before it is sent upstream. It returns the spendable balance after the
// reservation, ErrInsufficient, or ErrDuplicateRequest when the request id already has a reservation.
//
// Either way the reservation ends up as a 'freeze' row in the ledger before the upstream is called, so a crash
// cannot lose it (the reconciler returns it) and a repeated idempotent request collides on UNIQUE(request_id, type).
func (s *Service) Freeze(ctx context.Context, orgID int64, requestID string, amount int64) (int64, error) {
	if s.rdb == nil {
		return s.freezeMySQL(ctx, orgID, requestID, amount)
	}
	return s.freezeRedis(ctx, orgID, requestID, amount)
}

// ReleasedAttempts counts the reservations whose request id starts with prefix and that were released in full
// (the attempt failed and nothing was charged). The gateway uses it to number the attempts of one idempotent
// request: a failed attempt may be retried under the next number, a charged or running one may not.
// prefix must not contain the LIKE wildcards % and _.
func (s *Service) ReleasedAttempts(ctx context.Context, prefix string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM balance_txns WHERE request_id LIKE ? AND type = 'release'`, prefix+"%").Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count released attempts: %w", err)
	}
	return n, nil
}

// Settle finishes a reservation with the actual cost: the cost is charged, the rest is returned.
// cost is clamped to the reserved amount so a bad estimate can never push the balance negative.
// It returns the amount actually charged.
func (s *Service) Settle(ctx context.Context, orgID int64, requestID string, cost int64) (int64, error) {
	return s.close(ctx, orgID, requestID, cost, "settle")
}

// Release returns a whole reservation (the request failed before anything was consumed).
func (s *Service) Release(ctx context.Context, orgID int64, requestID string) error {
	_, err := s.close(ctx, orgID, requestID, 0, "release")
	return err
}

// close implements settle and release.
//
// The freeze ledger row is locked with SELECT ... FOR UPDATE first. A settle and a reconciliation release for
// the same request therefore serialize on that row, and the loser sees the other's ledger row and stops.
// UNIQUE(request_id, type) is the second line of defense against double settlement.
//
// The closing row is written with applied = 0 and the accounts row is not touched here: the folder adds it to the
// account later. The returned money goes back to the Redis copy right away, but only to the copy that was current
// when this transaction committed (the epoch read under a shared lock below). A copy loaded later was read from
// MySQL after this commit and already contains the refund; adding it again would create money.
func (s *Service) close(ctx context.Context, orgID int64, requestID string, cost int64, typ string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin %s: %w", typ, err)
	}
	defer tx.Rollback()

	var epoch int64
	if s.rdb != nil {
		// A shared lock: closes do not wait for each other, only for a load or a fold of this org.
		err := tx.QueryRowContext(ctx, `SELECT epoch FROM accounts WHERE org_id = ? FOR SHARE`, orgID).Scan(&epoch)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("read account epoch: %w", err)
		}
	}
	var frozen int64
	err = tx.QueryRowContext(ctx,
		`SELECT amount_micros FROM balance_txns WHERE request_id = ? AND type = 'freeze' FOR UPDATE`, requestID).Scan(&frozen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNoFreeze
	}
	if err != nil {
		return 0, fmt.Errorf("lock freeze row: %w", err)
	}
	var closed int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM balance_txns WHERE request_id = ? AND type IN ('settle','release')`, requestID).Scan(&closed); err != nil {
		return 0, fmt.Errorf("check closed: %w", err)
	}
	if closed > 0 {
		return 0, ErrAlreadyClosed
	}

	charged := min(max(cost, 0), frozen)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO balance_txns (org_id, request_id, type, amount_micros, applied) VALUES (?, ?, ?, ?, 0)`,
		orgID, requestID, typ, charged); err != nil {
		if isDuplicate(err) {
			return 0, ErrAlreadyClosed
		}
		return 0, fmt.Errorf("insert %s ledger row: %w", typ, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit %s: %w", typ, err)
	}
	if s.rdb != nil && frozen > charged {
		s.credit(ctx, orgID, epoch, frozen-charged)
	}
	return charged, nil
}

const (
	// recentWindow is how far back the frequent reconciler run looks, counted from the age at which a reservation is
	// stale. A leftover is normally released by the first run after it became stale, so a day is plenty.
	recentWindow = 24 * time.Hour
	// fullScanEvery is how often the reconciler checks the whole ledger instead.
	fullScanEvery = 24 * time.Hour
	// releaseBatch is how many reservations are looked up at a time.
	releaseBatch = 500
)

// ReleaseStale is the reconciliation step: a reservation that was never settled (the instance crashed
// mid-request, or the settle call failed) would keep money frozen forever. Reservations older than
// olderThan with no settle/release row are returned in full, at most limit of them. It returns how many were released.
//
// It checks every reservation ever made, so its cost grows with the ledger; see RunReconciler.
func (s *Service) ReleaseStale(ctx context.Context, olderThan time.Duration, limit int) (int, error) {
	released, _, err := s.releaseBetween(ctx, time.Unix(0, 0), time.Now().Add(-olderThan), limit)
	return released, err
}

// releaseBetween releases up to limit open reservations made in [from, to). more says whether another call is worth
// it: the limit was reached and at least one of the reservations found is closed now.
func (s *Service) releaseBetween(ctx context.Context, from, to time.Time, limit int) (released int, more bool, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT f.org_id, f.request_id FROM balance_txns f
		 WHERE f.type = 'freeze' AND f.created_at >= ? AND f.created_at < ?
		   AND NOT EXISTS (SELECT 1 FROM balance_txns c WHERE c.request_id = f.request_id AND c.type IN ('settle','release'))
		 LIMIT ?`, from.UTC(), to.UTC(), limit)
	if err != nil {
		return 0, false, fmt.Errorf("scan stale reservations: %w", err)
	}
	type item struct {
		org int64
		id  string
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.org, &it.id); err != nil {
			rows.Close()
			return 0, false, fmt.Errorf("scan stale row: %w", err)
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	failed := 0
	for _, it := range items {
		switch err := s.Release(ctx, it.org, it.id); {
		case err == nil:
			released++
		case errors.Is(err, ErrAlreadyClosed):
			// settled concurrently, or released by another instance: fine
		default:
			failed++
			slog.Error("failed to release stale reservation", "request_id", it.id, "err", err)
		}
	}
	return released, len(items) == limit && failed < len(items), nil
}

// releaseAll releases all stale reservations, batch by batch: those of the whole ledger if full is set, otherwise
// those that became stale within recentWindow.
func (s *Service) releaseAll(ctx context.Context, olderThan time.Duration, full bool) (int, error) {
	to := time.Now().Add(-olderThan)
	from := to.Add(-recentWindow)
	if full {
		from = time.Unix(0, 0)
	}
	total := 0
	for {
		n, more, err := s.releaseBetween(ctx, from, to, releaseBatch)
		total += n
		if err != nil || !more {
			return total, err
		}
	}
}

// RunReconciler releases stale reservations every interval until ctx is cancelled.
//
// The frequent runs only look at the last day of reservations. Checking all of them means one index lookup per
// request ever served, every minute, on every instance. The whole ledger is checked at startup (the gateway may have
// been down for longer than the window) and once a day, so an old open reservation is still released.
func (s *Service) RunReconciler(ctx context.Context, interval, olderThan time.Duration) {
	s.runReconciler(ctx, interval, olderThan, fullScanEvery)
}

func (s *Service) runReconciler(ctx context.Context, interval, olderThan, fullEvery time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	var lastFull time.Time // zero, so the first run is a full one
	for {
		full := time.Since(lastFull) >= fullEvery
		n, err := s.releaseAll(ctx, olderThan, full)
		if err != nil && ctx.Err() == nil {
			slog.Error("reconciliation failed", "err", err)
		}
		if n > 0 {
			slog.Info("released stale reservations", "count", n)
		}
		if full && err == nil { // after an error the next run is a full one again
			lastFull = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Account is a snapshot of an org account.
type Account struct {
	Balance int64
	Frozen  int64
}

// Get returns the account of an org (zero values if it does not exist). It folds pending ledger rows first, so the
// numbers include every settled request.
func (s *Service) Get(ctx context.Context, orgID int64) (Account, error) {
	if err := s.Fold(ctx, orgID); err != nil {
		return Account{}, err
	}
	var a Account
	err := s.db.QueryRowContext(ctx, `SELECT balance_micros, frozen_micros FROM accounts WHERE org_id = ?`, orgID).
		Scan(&a.Balance, &a.Frozen)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, nil
	}
	return a, err
}

func isDuplicate(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062 // 1062 = duplicate entry for a unique key
}
