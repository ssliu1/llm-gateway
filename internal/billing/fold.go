package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// foldHook, when set by a test, runs inside lockAndFold after the pending rows are claimed and before they are summed.
var foldHook func()

// errNoAccount is returned by lockAndFold when the org has no accounts row.
var errNoAccount = errors.New("no account")

// lockAndFold locks the org's accounts row and adds every unapplied ledger row of the org to it.
//
// Folding is what makes settlement asynchronous: requests write their ledger rows with applied = 0 and never update
// the accounts row, so they do not queue on one row lock. Folding sums those rows into one UPDATE:
//
//	freeze  (amount a):                   balance -= a, frozen += a
//	settle  (charged c, reservation f):   balance += f - c, frozen -= f
//	release (reservation f):              balance += f, frozen -= f
//
// New rows can still be committed while this runs: settles and releases of an instance without Redis do not lock
// the accounts row. So the pending rows are claimed first and exactly the claimed rows are summed and marked; a row
// committed later stays pending for the next fold. A settle row can only exist after its freeze row was committed,
// so whenever a settle is claimed its freeze is claimed too or already applied, and frozen never goes negative. If the ledger ever described more spending than was paid in, the CHECK constraint on
// balance_micros would make the fold fail instead of hiding it.
//
// The caller must run it inside a transaction (READ COMMITTED, so the UPDATE below takes no gap locks that would
// block other orgs' inserts) and commit.
func lockAndFold(ctx context.Context, tx *sql.Tx, orgID int64) error {
	var epoch int64
	err := tx.QueryRowContext(ctx, `SELECT epoch FROM accounts WHERE org_id = ? FOR UPDATE`, orgID).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return errNoAccount
	}
	if err != nil {
		return fmt.Errorf("lock account: %w", err)
	}
	// Claim the pending rows first (applied = 2, never visible outside this transaction), then sum exactly the
	// claimed rows. Summing first and marking afterwards was a bug: a row committed between the two statements was
	// marked applied without being added (a settle from an instance that does not lock the accounts row, found in CI).
	res, err := tx.ExecContext(ctx, `UPDATE balance_txns SET applied = 2 WHERE applied = 0 AND org_id = ?`, orgID)
	if err != nil {
		return fmt.Errorf("claim ledger rows: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if foldHook != nil {
		foldHook()
	}
	var froze, unfroze, charged int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE WHEN c.type = 'freeze' THEN c.amount_micros ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN c.type IN ('settle','release') THEN f.amount_micros ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN c.type = 'settle' THEN c.amount_micros ELSE 0 END), 0)
		FROM balance_txns c
		LEFT JOIN balance_txns f ON f.request_id = c.request_id AND f.type = 'freeze'
		WHERE c.applied = 2 AND c.org_id = ?`, orgID).Scan(&froze, &unfroze, &charged); err != nil {
		return fmt.Errorf("sum claimed ledger rows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE balance_txns SET applied = 1 WHERE applied = 2 AND org_id = ?`, orgID); err != nil {
		return fmt.Errorf("mark ledger rows applied: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE accounts SET balance_micros = balance_micros - ? + ? - ?, frozen_micros = frozen_micros + ? - ? WHERE org_id = ?`,
		froze, unfroze, charged, froze, unfroze, orgID); err != nil {
		return fmt.Errorf("apply ledger rows to account: %w", err)
	}
	return nil
}

// Fold adds the org's unapplied ledger rows to its accounts row (see lockAndFold).
func (s *Service) Fold(ctx context.Context, orgID int64) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin fold: %w", err)
	}
	defer tx.Rollback()
	if err := lockAndFold(ctx, tx, orgID); err != nil {
		if errors.Is(err, errNoAccount) {
			return nil
		}
		return fmt.Errorf("fold org %d: %w", orgID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit fold: %w", err)
	}
	return nil
}

// FoldAll folds every org that has unapplied ledger rows and returns how many orgs it folded.
func (s *Service) FoldAll(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT org_id FROM balance_txns WHERE applied = 0`)
	if err != nil {
		return 0, fmt.Errorf("list orgs to fold: %w", err)
	}
	var orgs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan org id: %w", err)
		}
		orgs = append(orgs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("list orgs to fold: %w", err)
	}
	// One org that fails (for example a CHECK violation) must not stop the others from being folded.
	var firstErr error
	for _, org := range orgs {
		if err := s.Fold(ctx, org); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return len(orgs), firstErr
}

// RunFolder folds pending ledger rows every interval until ctx is cancelled, so the accounts table (shown in the
// console and used by MySQL reservations) is at most about one interval behind the ledger.
func (s *Service) RunFolder(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.FoldAll(ctx); err != nil && ctx.Err() == nil {
				slog.Error("folding ledger rows into accounts failed", "err", err)
			}
		}
	}
}

// Audit compares an org's account with what its whole ledger says.
type Audit struct {
	Account Account
	TopUps  int64 // sum of top-ups
	Charged int64 // sum of settled (charged) amounts
	Open    int64 // sum of reservations that are neither settled nor released
	// ClosedTwice counts requests with more than one settle or release row (must be 0).
	ClosedTwice int
	// RedisAvail is the spendable balance in the Redis copy, if there is one (HasCopy).
	RedisAvail int64
	HasCopy    bool
}

// Conserved reports whether the account matches the ledger: balance = top-ups - charged - open reservations,
// frozen = open reservations, and no request was closed twice.
func (a Audit) Conserved() bool {
	return a.Account.Balance == a.TopUps-a.Charged-a.Open && a.Account.Frozen == a.Open && a.ClosedTwice == 0
}

// Check folds the org and audits it against the full ledger. It is meant for tests and operators (it scans all of
// the org's ledger rows), not for the request path.
func (s *Service) Check(ctx context.Context, orgID int64) (Audit, error) {
	var a Audit
	acc, err := s.Get(ctx, orgID)
	if err != nil {
		return a, err
	}
	a.Account = acc
	if err := s.db.QueryRowContext(ctx, `
		SELECT
		  (SELECT COALESCE(SUM(amount_micros),0) FROM balance_txns WHERE org_id = ? AND type = 'topup'),
		  (SELECT COALESCE(SUM(amount_micros),0) FROM balance_txns WHERE org_id = ? AND type = 'settle'),
		  (SELECT COALESCE(SUM(f.amount_micros),0) FROM balance_txns f WHERE f.org_id = ? AND f.type = 'freeze'
		     AND NOT EXISTS (SELECT 1 FROM balance_txns c WHERE c.request_id = f.request_id AND c.type IN ('settle','release'))),
		  (SELECT COUNT(*) FROM (SELECT request_id FROM balance_txns WHERE org_id = ? AND type IN ('settle','release')
		     GROUP BY request_id HAVING COUNT(*) > 1) d)`,
		orgID, orgID, orgID, orgID).Scan(&a.TopUps, &a.Charged, &a.Open, &a.ClosedTwice); err != nil {
		return a, fmt.Errorf("audit ledger: %w", err)
	}
	if s.rdb != nil {
		c, ok, err := s.readCopy(ctx, orgID)
		if err != nil {
			return a, err
		}
		a.RedisAvail, a.HasCopy = c.avail, ok
	}
	return a, nil
}
