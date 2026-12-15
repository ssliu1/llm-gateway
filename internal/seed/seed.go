// Package seed writes a minimal data set for dev/demo environments: an org, a project, an API key, a mock provider and a model alias.
// The admin API only arrives in v0.4; until then this lets docker compose come up ready to call.
package seed

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ssliu1/llm-gateway/internal/auth"
)

type Options struct {
	APIKey      string // plaintext key; if empty no key is created
	MockBaseURL string // mock provider address
	RPM, TPM    int
}

// Run is idempotent: running it repeatedly does not create duplicate data.
func Run(ctx context.Context, db *sql.DB, o Options) error {
	if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO orgs (name) VALUES ('demo')"); err != nil {
		return fmt.Errorf("seed orgs: %w", err)
	}
	var orgID int64
	if err := db.QueryRowContext(ctx, "SELECT id FROM orgs WHERE name='demo'").Scan(&orgID); err != nil {
		return fmt.Errorf("seed: query org: %w", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO projects (org_id, name) VALUES (?, 'demo')", orgID); err != nil {
		return fmt.Errorf("seed projects: %w", err)
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, "SELECT id FROM projects WHERE org_id=? AND name='demo'", orgID).Scan(&projectID); err != nil {
		return fmt.Errorf("seed: query project: %w", err)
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
		if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO models (alias, description) VALUES ('chat-default', 'Default chat model (mock)')"); err != nil {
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
