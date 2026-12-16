package usage

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"
)

// Aggregate rebuilds the usage_hourly rows for every hour that overlaps [from, to).
//
// It recomputes from usage_events and overwrites (instead of adding to the existing row). That makes it idempotent:
// running it twice, or running it while late events are still arriving, never double counts. The design doc sketches an
// accumulating "ON DUPLICATE KEY UPDATE x = x + ..." which would need an exactly-once watermark; recomputing a few
// recent hours is simpler and cheap because only the last hours can still change.
//
// An error is a request that failed (status >= 400) other than 499 (the client went away, not a failure of ours).
//
// It runs in a READ COMMITTED transaction. Under the default REPEATABLE READ, the SELECT part of INSERT ... SELECT
// takes shared next-key locks on every usage_events row it scans (about 150,000 in the HPA experiment). Request ids
// are random, so the usage writers' batch inserts land all over the primary key, need insert-intention locks in those
// gaps, and deadlock with the rollup; each lost batch was dropped. Under READ COMMITTED the scan is a consistent
// read without row locks. Events committed after the snapshot are simply counted by the next run.
func Aggregate(ctx context.Context, db *sql.DB, from, to time.Time) error {
	from = from.UTC().Truncate(time.Hour)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin usage rollup: %w", err)
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO usage_hourly (hour, key_id, model_alias, provider_id, requests, cached_requests,
		                          tokens_in, tokens_out, cost_micros, errors, latency_ms_sum)
		SELECT DATE_FORMAT(created_at, '%Y-%m-%d %H:00:00'), key_id, model_alias, provider_id,
		       COUNT(*), SUM(cached), SUM(prompt_tokens), SUM(completion_tokens), SUM(cost_micros),
		       SUM(status >= 400 AND status <> 499), SUM(latency_ms)
		FROM usage_events
		WHERE created_at >= ? AND created_at < ?
		GROUP BY 1, key_id, model_alias, provider_id
		ON DUPLICATE KEY UPDATE requests = VALUES(requests), cached_requests = VALUES(cached_requests),
		  tokens_in = VALUES(tokens_in), tokens_out = VALUES(tokens_out), cost_micros = VALUES(cost_micros),
		  errors = VALUES(errors), latency_ms_sum = VALUES(latency_ms_sum)`,
		from, to.UTC())
	if err != nil {
		return fmt.Errorf("aggregate usage_hourly: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage rollup: %w", err)
	}
	return nil
}

// Backfill aggregates everything that exists in usage_events (used once at startup).
func Backfill(ctx context.Context, db *sql.DB) error {
	var oldest sql.NullTime
	if err := db.QueryRowContext(ctx, "SELECT MIN(created_at) FROM usage_events").Scan(&oldest); err != nil {
		return fmt.Errorf("find oldest usage event: %w", err)
	}
	if !oldest.Valid {
		return nil
	}
	return Aggregate(ctx, db, oldest.Time, time.Now().Add(time.Hour))
}

// PurgeEvents deletes detail rows older than the retention period, in small batches so it never holds long locks.
// The hourly rollup keeps the history. It returns the number of deleted rows.
func PurgeEvents(ctx context.Context, db *sql.DB, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-olderThan)
	var total int64
	for {
		res, err := db.ExecContext(ctx, "DELETE FROM usage_events WHERE created_at < ? LIMIT 5000", cutoff)
		if err != nil {
			return total, fmt.Errorf("purge usage events: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n
		if n < 5000 {
			return total, nil
		}
	}
}

// RunAggregator backfills once, then every interval recomputes the last lookback hours; once a day it purges old details.
func RunAggregator(ctx context.Context, db *sql.DB, interval, lookback, retention time.Duration) {
	if err := Backfill(ctx, db); err != nil {
		slog.Error("usage backfill failed", "err", err)
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	lastPurge := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if err := Aggregate(ctx, db, now.Add(-lookback), now.Add(time.Hour)); err != nil {
				slog.Error("usage aggregation failed", "err", err)
			}
			if now.Sub(lastPurge) > 24*time.Hour {
				if n, err := PurgeEvents(ctx, db, retention); err != nil {
					slog.Error("usage purge failed", "err", err)
				} else if n > 0 {
					slog.Info("purged old usage events", "count", n)
				}
				lastPurge = now
			}
		}
	}
}
