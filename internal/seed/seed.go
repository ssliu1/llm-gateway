// Package seed 在开发/演示环境里写入一组最小数据：一个组织、项目、API Key、mock 供应商和模型别名。
// 管理 API 在 v0.4 才有，在此之前用它让 docker compose 起来就能直接调用。
package seed

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ssliu1/llm-gateway/internal/auth"
)

type Options struct {
	APIKey      string // 明文 key；为空则不创建 key
	MockBaseURL string // mock 供应商地址
	RPM, TPM    int
}

// Run 是幂等的：重复执行不会产生重复数据。
func Run(ctx context.Context, db *sql.DB, o Options) error {
	if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO orgs (name) VALUES ('demo')"); err != nil {
		return fmt.Errorf("seed orgs: %w", err)
	}
	var orgID int64
	if err := db.QueryRowContext(ctx, "SELECT id FROM orgs WHERE name='demo'").Scan(&orgID); err != nil {
		return fmt.Errorf("seed 查询 org: %w", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO projects (org_id, name) VALUES (?, 'demo')", orgID); err != nil {
		return fmt.Errorf("seed projects: %w", err)
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, "SELECT id FROM projects WHERE org_id=? AND name='demo'", orgID).Scan(&projectID); err != nil {
		return fmt.Errorf("seed 查询 project: %w", err)
	}
	if o.APIKey != "" {
		prefix := o.APIKey
		if len(prefix) > 10 {
			prefix = prefix[:10]
		}
		if _, err := db.ExecContext(ctx,
			`INSERT IGNORE INTO api_keys (project_id, key_hash, prefix, rpm, tpm) VALUES (?, ?, ?, ?, ?)`,
			projectID, auth.Hash(o.APIKey), prefix, o.RPM, o.TPM); err != nil {
			return fmt.Errorf("seed api_keys: %w", err)
		}
	}
	if o.MockBaseURL != "" {
		if _, err := db.ExecContext(ctx,
			"INSERT IGNORE INTO providers (name, kind, base_url) VALUES ('mock-a', 'mock', ?)", o.MockBaseURL); err != nil {
			return fmt.Errorf("seed providers: %w", err)
		}
		if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO models (alias, description) VALUES ('chat-default', '默认对话模型（mock）')"); err != nil {
			return fmt.Errorf("seed models: %w", err)
		}
		var n int
		db.QueryRowContext(ctx, "SELECT COUNT(*) FROM model_routes").Scan(&n)
		if n == 0 {
			if _, err := db.ExecContext(ctx, `INSERT INTO model_routes (model_id, provider_id, upstream_model, priority, weight)
				SELECT m.id, p.id, 'mock-chat', 0, 1 FROM models m, providers p WHERE m.alias='chat-default' AND p.name='mock-a'`); err != nil {
				return fmt.Errorf("seed model_routes: %w", err)
			}
		}
	}
	return nil
}
