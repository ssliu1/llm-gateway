package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-sql-driver/mysql"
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

// Service owns all balance changes. Balance is real money, so it lives in MySQL (not Redis):
// every change happens in a transaction together with its ledger row.
type Service struct {
	db *sql.DB
}

// New returns a billing service backed by the given database.
func New(db *sql.DB) *Service { return &Service{db: db} }

// TopUp adds money to an org account (manual credit; there is no online payment).
// ref makes the credit idempotent: repeating the same ref does nothing the second time.
func (s *Service) TopUp(ctx context.Context, orgID, amount int64, ref string) error {
	if amount <= 0 {
		return fmt.Errorf("top up amount must be positive, got %d", amount)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin top up: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO balance_txns (org_id, request_id, type, amount_micros) VALUES (?, ?, 'topup', ?)`,
		orgID, "topup-"+ref, amount); err != nil {
		if isDuplicate(err) {
			return nil // already credited
		}
		return fmt.Errorf("insert top up ledger row: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO accounts (org_id, balance_micros) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE balance_micros = balance_micros + VALUES(balance_micros)`,
		orgID, amount); err != nil {
		return fmt.Errorf("credit account: %w", err)
	}
	return tx.Commit()
}

// Freeze reserves amount for a request before it is sent upstream.
//
// The core is one conditional UPDATE: "balance_micros >= amount" is checked and the money moved in a single
// atomic statement, so 100 concurrent requests against a balance that only covers 5 reservations succeed
// exactly 5 times and the balance can never go negative. Compared with SELECT-then-UPDATE (race window)
// or SELECT ... FOR UPDATE (every request serializes on a row lock for the whole transaction),
// the conditional UPDATE only holds the row lock for the single statement.
//
// It returns the spendable balance after the reservation.
func (s *Service) Freeze(ctx context.Context, orgID int64, requestID string, amount int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin freeze: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
		`UPDATE accounts SET balance_micros = balance_micros - ?, frozen_micros = frozen_micros + ?
		 WHERE org_id = ? AND balance_micros >= ?`, amount, amount, orgID, amount)
	if err != nil {
		return 0, fmt.Errorf("freeze update: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("freeze rows affected: %w", err)
	}
	if n == 0 {
		return 0, ErrInsufficient // either no account or not enough balance
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO balance_txns (org_id, request_id, type, amount_micros) VALUES (?, ?, 'freeze', ?)`,
		orgID, requestID, amount); err != nil {
		if isDuplicate(err) {
			return 0, ErrDuplicateRequest // the transaction rolls back, so the balance is untouched
		}
		return 0, fmt.Errorf("insert freeze ledger row: %w", err)
	}
	var balance int64
	if err := tx.QueryRowContext(ctx, `SELECT balance_micros FROM accounts WHERE org_id = ?`, orgID).Scan(&balance); err != nil {
		return 0, fmt.Errorf("read balance: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit freeze: %w", err)
	}
	return balance, nil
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
func (s *Service) close(ctx context.Context, orgID int64, requestID string, cost int64, typ string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin %s: %w", typ, err)
	}
	defer tx.Rollback()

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

	charged := cost
	if charged > frozen {
		charged = frozen
	}
	if charged < 0 {
		charged = 0
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO balance_txns (org_id, request_id, type, amount_micros) VALUES (?, ?, ?, ?)`,
		orgID, requestID, typ, charged); err != nil {
		if isDuplicate(err) {
			return 0, ErrAlreadyClosed
		}
		return 0, fmt.Errorf("insert %s ledger row: %w", typ, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE accounts SET frozen_micros = frozen_micros - ?, balance_micros = balance_micros + ? WHERE org_id = ?`,
		frozen, frozen-charged, orgID); err != nil {
		return 0, fmt.Errorf("update account on %s: %w", typ, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit %s: %w", typ, err)
	}
	return charged, nil
}

// ReleaseStale is the reconciliation step: a reservation that was never settled (the instance crashed
// mid-request, or the settle call failed) would keep money frozen forever. Reservations older than
// olderThan with no settle/release row are returned in full. It returns how many were released.
func (s *Service) ReleaseStale(ctx context.Context, olderThan time.Duration, limit int) (int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT f.org_id, f.request_id FROM balance_txns f
		 WHERE f.type = 'freeze' AND f.created_at < ?
		   AND NOT EXISTS (SELECT 1 FROM balance_txns c WHERE c.request_id = f.request_id AND c.type IN ('settle','release'))
		 LIMIT ?`, time.Now().UTC().Add(-olderThan), limit)
	if err != nil {
		return 0, fmt.Errorf("scan stale reservations: %w", err)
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
			return 0, fmt.Errorf("scan stale row: %w", err)
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	released := 0
	for _, it := range items {
		switch err := s.Release(ctx, it.org, it.id); {
		case err == nil:
			released++
		case errors.Is(err, ErrAlreadyClosed):
			// settled concurrently, fine
		default:
			slog.Error("failed to release stale reservation", "request_id", it.id, "err", err)
		}
	}
	return released, nil
}

// RunReconciler runs ReleaseStale periodically until ctx is cancelled.
func (s *Service) RunReconciler(ctx context.Context, interval, olderThan time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := s.ReleaseStale(ctx, olderThan, 500)
			if err != nil {
				slog.Error("reconciliation failed", "err", err)
			} else if n > 0 {
				slog.Info("released stale reservations", "count", n)
			}
		}
	}
}

// Account is a snapshot of an org account.
type Account struct {
	Balance int64
	Frozen  int64
}

// Get returns the account of an org (zero values if it does not exist).
func (s *Service) Get(ctx context.Context, orgID int64) (Account, error) {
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
