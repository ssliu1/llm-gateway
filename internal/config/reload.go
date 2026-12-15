package config

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// Channel is the Redis pub/sub channel on which config changes are announced.
const Channel = "llmgw:config"

// Bump records a configuration change: version + 1 in MySQL, then a notification to every instance.
// The admin API (v0.4) calls it after each write.
//
// The notification is best effort: if the publish is lost, the periodic version check in Reloader.Run still
// picks the change up, so the worst case is a delay, not a missed update.
func Bump(ctx context.Context, db *sql.DB, rdb redis.Cmdable) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin config bump: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE config_version SET version = version + 1 WHERE id = 1"); err != nil {
		return 0, fmt.Errorf("bump config version: %w", err)
	}
	var v int64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM config_version WHERE id = 1").Scan(&v); err != nil {
		return 0, fmt.Errorf("read config version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit config bump: %w", err)
	}
	// Publish only after the commit, otherwise an instance could reload before the new data is visible.
	if err := rdb.Publish(ctx, Channel, v).Err(); err != nil {
		slog.Warn("config change notification failed; instances will pick it up by polling", "version", v, "err", err)
	}
	return v, nil
}

// Reloader keeps a Holder in sync with MySQL.
//
// Why replace the whole snapshot instead of mutating it under a lock: reads happen on every request and writes
// almost never, so readers take no lock at all (one atomic pointer load) and a writer builds a complete new
// snapshot off to the side and swaps it in. A request therefore always sees one consistent configuration.
// Different instances may switch at slightly different moments; that short inconsistency is acceptable for configuration.
type Reloader struct {
	DB        *sql.DB
	Holder    *Holder
	RDB       redis.UniversalClient
	PollEvery time.Duration // how often to compare versions as a fallback (30s in production)
	Decrypt   Decrypter     // optional: decrypts provider credentials
	OnReload  func(v int64) // optional: called after each successful reload
}

// Run blocks until ctx is cancelled.
func (r *Reloader) Run(ctx context.Context) {
	sub := r.RDB.Subscribe(ctx, Channel)
	defer sub.Close()
	msgs := sub.Channel()
	ticker := time.NewTicker(r.PollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-msgs:
			r.reload(ctx)
		case <-ticker.C:
			var v int64
			if err := r.DB.QueryRowContext(ctx, "SELECT version FROM config_version WHERE id = 1").Scan(&v); err != nil {
				slog.Warn("config version check failed", "err", err)
				continue
			}
			if v != r.Holder.Load().Version {
				r.reload(ctx)
			}
		}
	}
}

// reload builds a new snapshot; on failure the old snapshot stays in use.
func (r *Reloader) reload(ctx context.Context) {
	snap, err := LoadWith(ctx, r.DB, r.Decrypt)
	if err != nil {
		slog.Error("config reload failed, keeping the previous snapshot", "err", err)
		return
	}
	if snap.Version == r.Holder.Load().Version {
		return
	}
	r.Holder.Store(snap)
	slog.Info("config reloaded", "version", snap.Version)
	if r.OnReload != nil {
		r.OnReload(snap.Version)
	}
}
