// Package db connects to MySQL and runs migrations.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql" // registers the mysql driver
)

// Open opens the connection pool and pings to confirm it works.
// It appends multiStatements=true (a migration file holds several statements) and parseTime=true to the DSN.
func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn += sep + "multiStatements=true&parseTime=true&loc=UTC"
	d, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("open MySQL: %w", err)
	}
	d.SetMaxOpenConns(50)
	d.SetMaxIdleConns(20)
	d.SetConnMaxLifetime(30 * time.Minute)
	if err := d.PingContext(ctx); err != nil {
		d.Close()
		return nil, fmt.Errorf("connect to MySQL: %w", err)
	}
	return d, nil
}

// Migrate runs the .sql files that have not been applied yet, in file-name order.
// When several gateway instances start at once, MySQL GET_LOCK makes sure only one of them runs the migrations.
func Migrate(ctx context.Context, d *sql.DB, files fs.FS) error {
	// The lock is bound to a connection, so the same connection must be used throughout.
	conn, err := d.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get migration connection: %w", err)
	}
	defer conn.Close()

	var got int
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK('llmgw_migrate', 60)").Scan(&got); err != nil || got != 1 {
		return fmt.Errorf("acquire migration lock failed (got=%d): %v", got, err)
	}
	defer func() {
		if _, err := conn.ExecContext(context.Background(), "SELECT RELEASE_LOCK('llmgw_migrate')"); err != nil {
			slog.Warn("releasing migration lock failed (it is freed when the connection closes)", "err", err)
		}
	}()

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name VARCHAR(255) PRIMARY KEY,
		applied_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3))`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := fs.Glob(files, "*.sql")
	if err != nil {
		return fmt.Errorf("list migration files: %w", err)
	}
	sort.Strings(entries)

	for _, name := range entries {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE name = ?", name).Scan(&exists); err != nil {
			return fmt.Errorf("query migration record %s: %w", name, err)
		}
		if exists > 0 {
			continue
		}
		body, err := fs.ReadFile(files, name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		if _, err := conn.ExecContext(ctx, string(body)); err != nil {
			return fmt.Errorf("run migration %s: %w", name, err)
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (name) VALUES (?)", name); err != nil {
			return fmt.Errorf("record migration %s: %w", name, err)
		}
	}
	return nil
}
