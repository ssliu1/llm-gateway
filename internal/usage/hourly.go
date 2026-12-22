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
// It recomputes from usage_events and replaces the existing row (instead of adding to it). That makes it idempotent:
// running it twice, or running it while late events are still arriving, never double counts. The design doc sketches an
// accumulating "ON DUPLICATE KEY UPDATE x = x + ..." which would need an exactly-once watermark; recomputing a few
// recent hours is simpler and cheap because only the last hours can still change.
//
// A row is only replaced when the events hold at least as many requests as it counts. Events are only ever added or
// purged, so finding fewer means that part of the hour was purged, and the stored row is then the only full record.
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
		                          tokens_in, tokens_in_cached, tokens_out, cost_micros, errors, latency_ms_sum)
		SELECT DATE_FORMAT(created_at, '%Y-%m-%d %H:00:00'), key_id, model_alias, provider_id,
		       COUNT(*), SUM(cached), SUM(prompt_tokens), SUM(cached_prompt_tokens), SUM(completion_tokens), SUM(cost_micros),
		       SUM(status >= 400 AND status <> 499), SUM(latency_ms)
		FROM usage_events
		WHERE created_at >= ? AND created_at < ?
		GROUP BY 1, key_id, model_alias, provider_id
		ON DUPLICATE KEY UPDATE
		  cached_requests  = IF(VALUES(requests) >= requests, VALUES(cached_requests), cached_requests),
		  tokens_in        = IF(VALUES(requests) >= requests, VALUES(tokens_in), tokens_in),
		  tokens_in_cached = IF(VALUES(requests) >= requests, VALUES(tokens_in_cached), tokens_in_cached),
		  tokens_out       = IF(VALUES(requests) >= requests, VALUES(tokens_out), tokens_out),
		  cost_micros      = IF(VALUES(requests) >= requests, VALUES(cost_micros), cost_micros),
		  errors           = IF(VALUES(requests) >= requests, VALUES(errors), errors),
		  latency_ms_sum   = IF(VALUES(requests) >= requests, VALUES(latency_ms_sum), latency_ms_sum),
		  requests         = GREATEST(VALUES(requests), requests)`, // last: the lines above compare with the old value
		from, to.UTC())
	if err != nil {
		return fmt.Errorf("aggregate usage_hourly: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage rollup: %w", err)
	}
	return nil
}

// Backfill aggregates everything that exists in usage_events (used once at startup). The oldest hour may have lost part
// of its events to a purge; Aggregate then keeps the stored row. On a fresh database there is no stored row, so the
// first, incomplete hour is aggregated like any other.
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
//
// It deletes whole hours only, so an hour can always be recomputed in full or not at all; events are kept up to an
// hour longer for that. It goes from old to new, so a purge that is interrupted leaves at most one hour incomplete.
// The marks of stopped tasks go too, as the calls of these tasks are gone.
func PurgeEvents(ctx context.Context, db *sql.DB, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-olderThan).Truncate(time.Hour)
	if _, err := db.ExecContext(ctx, "DELETE FROM run_stops WHERE stopped_at < ?", cutoff); err != nil {
		return 0, fmt.Errorf("purge stopped tasks: %w", err)
	}
	var total int64
	for {
		res, err := db.ExecContext(ctx, "DELETE FROM usage_events WHERE created_at < ? ORDER BY created_at LIMIT 5000", cutoff)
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
