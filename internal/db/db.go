// Package db 负责连接 MySQL 并执行迁移。
package db

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql" // 注册 mysql 驱动
)

// Open 打开连接池并 Ping 确认可用。
// DSN 里会自动补上 multiStatements=true（迁移文件里一个文件含多条语句）和 parseTime=true。
func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn += sep + "multiStatements=true&parseTime=true&loc=UTC"
	d, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开 MySQL: %w", err)
	}
	d.SetMaxOpenConns(50)
	d.SetMaxIdleConns(20)
	d.SetConnMaxLifetime(30 * time.Minute)
	if err := d.PingContext(ctx); err != nil {
		d.Close()
		return nil, fmt.Errorf("连接 MySQL: %w", err)
	}
	return d, nil
}

// Migrate 按文件名顺序执行还没执行过的 .sql 文件。
// 多个网关实例同时启动时，用 MySQL 的 GET_LOCK 互斥，保证迁移只被一个实例执行。
func Migrate(ctx context.Context, d *sql.DB, files fs.FS) error {
	// 锁是绑在连接上的，所以必须固定用同一个连接。
	conn, err := d.Conn(ctx)
	if err != nil {
		return fmt.Errorf("获取迁移连接: %w", err)
	}
	defer conn.Close()

	var got int
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK('llmgw_migrate', 60)").Scan(&got); err != nil || got != 1 {
		return fmt.Errorf("获取迁移锁失败 (got=%d): %v", got, err)
	}
	defer conn.ExecContext(context.Background(), "SELECT RELEASE_LOCK('llmgw_migrate')")

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name VARCHAR(255) PRIMARY KEY,
		applied_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3))`); err != nil {
		return fmt.Errorf("创建 schema_migrations: %w", err)
	}

	entries, err := fs.Glob(files, "*.sql")
	if err != nil {
		return fmt.Errorf("列出迁移文件: %w", err)
	}
	sort.Strings(entries)

	for _, name := range entries {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE name = ?", name).Scan(&exists); err != nil {
			return fmt.Errorf("查询迁移记录 %s: %w", name, err)
		}
		if exists > 0 {
			continue
		}
		body, err := fs.ReadFile(files, name)
		if err != nil {
			return fmt.Errorf("读取迁移 %s: %w", name, err)
		}
		if _, err := conn.ExecContext(ctx, string(body)); err != nil {
			return fmt.Errorf("执行迁移 %s: %w", name, err)
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (name) VALUES (?)", name); err != nil {
			return fmt.Errorf("记录迁移 %s: %w", name, err)
		}
	}
	return nil
}
