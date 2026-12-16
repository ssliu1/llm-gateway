package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// freezeMySQL reserves balance directly in MySQL. It is the only path without Redis and the fallback when Redis
// fails.
//
// The core is one conditional UPDATE: "balance_micros >= amount" is checked and the money moved in a single
// atomic statement, so 100 concurrent requests against a balance that only covers 5 reservations succeed
// exactly 5 times and the balance can never go negative. Before it, pending ledger rows are folded in, because the
// accounts row alone does not include requests that reserved or settled since the last fold.
//
// The UPDATE also increases the epoch. A Redis copy of this balance, if one exists, was loaded before this
// reservation and does not know about it; with the new epoch, no reservation taken from that old copy can be written
// to the ledger any more (see freezeRedis), so the two paths can never spend the same money twice.
//
// All of this holds the org's accounts row lock until commit, so reservations made here serialize per org, as all
// reservations did before Redis was used.
func (s *Service) freezeMySQL(ctx context.Context, orgID int64, requestID string, amount int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("begin freeze: %w", err)
	}
	defer tx.Rollback()

	if err := lockAndFold(ctx, tx, orgID); err != nil {
		if errors.Is(err, errNoAccount) {
			return 0, ErrInsufficient
		}
		return 0, err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE accounts SET balance_micros = balance_micros - ?, frozen_micros = frozen_micros + ?, epoch = epoch + 1
		 WHERE org_id = ? AND balance_micros >= ?`, amount, amount, orgID, amount)
	if err != nil {
		return 0, fmt.Errorf("freeze update: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("freeze rows affected: %w", err)
	}
	if n == 0 {
		return 0, ErrInsufficient
	}
	// applied = 1: the UPDATE above already moved the money in the accounts row.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO balance_txns (org_id, request_id, type, amount_micros, applied) VALUES (?, ?, 'freeze', ?, 1)`,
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
