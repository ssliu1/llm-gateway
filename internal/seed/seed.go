// Package seed writes a minimal data set for dev/demo environments: an org, a project, an API key, a mock provider and a model alias.
// The admin API only arrives in v0.4; until then this lets docker compose come up ready to call.
package seed

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ssliu1/llm-gateway/internal/auth"
	"github.com/ssliu1/llm-gateway/internal/billing"
)

type Options struct {
	APIKey        string // plaintext key; if empty no key is created
	MockBaseURL   string // mock provider address
	RPM, TPM      int
	BalanceMicros int64 // initial balance credited to the demo org (once)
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
		// A second provider of kind anthropic (the mock serves /v1/messages too) to demo protocol conversion.
		if _, err := db.ExecContext(ctx,
			"INSERT IGNORE INTO providers (name, kind, base_url) VALUES ('mock-claude', 'anthropic', ?)", o.MockBaseURL); err != nil {
			return fmt.Errorf("seed anthropic provider: %w", err)
		}
		aliases := []struct{ alias, desc, upstream string }{
			{"chat-default", "Default chat model (mock)", "mock-chat"},
			{"embed-default", "Default embedding model (mock)", "mock-embed"},
			{"rerank-default", "Default rerank model (mock)", "mock-rerank"},
		}
		claude := "claude-mock-1"
		for _, a := range aliases {
			if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO models (alias, description) VALUES (?, ?)", a.alias, a.desc); err != nil {
				return fmt.Errorf("seed models: %w", err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO model_routes (model_id, provider_id, upstream_model, priority, weight)
				SELECT m.id, p.id, ?, 0, 1 FROM models m, providers p
				WHERE m.alias = ? AND p.name = 'mock-a'
				  AND NOT EXISTS (SELECT 1 FROM model_routes r WHERE r.model_id = m.id)`, a.upstream, a.alias); err != nil {
				return fmt.Errorf("seed model_routes: %w", err)
			}
		}
		if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO models (alias, description) VALUES ('claude-default', 'Anthropic-protocol demo (mock)')"); err != nil {
			return fmt.Errorf("seed claude model: %w", err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO model_routes (model_id, provider_id, upstream_model, priority, weight)
			SELECT m.id, p.id, ?, 0, 1 FROM models m, providers p
			WHERE m.alias = 'claude-default' AND p.name = 'mock-claude'
			  AND NOT EXISTS (SELECT 1 FROM model_routes r WHERE r.model_id = m.id)`, claude); err != nil {
			return fmt.Errorf("seed claude route: %w", err)
		}
		// Demo prices (micro-units per million tokens); only inserted once per provider.
		var np int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM prices").Scan(&np); err != nil {
			return fmt.Errorf("count prices: %w", err)
		}
		if np == 0 {
			if _, err := db.ExecContext(ctx, `INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros)
				SELECT p.id, v.m, v.i, v.o FROM providers p,
				  (SELECT 'mock-chat' m, 500000 i, 1500000 o UNION ALL SELECT 'mock-embed', 100000, 0 UNION ALL SELECT 'mock-rerank', 100000, 0) v
				WHERE p.name = 'mock-a'`); err != nil {
				return fmt.Errorf("seed prices: %w", err)
			}
		}
	}
	if o.MockBaseURL != "" {
		if _, err := db.ExecContext(ctx, `INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros)
			SELECT p.id, 'claude-mock-1', 3000000, 15000000 FROM providers p
			WHERE p.name = 'mock-claude' AND NOT EXISTS (SELECT 1 FROM prices x WHERE x.provider_id = p.id)`); err != nil {
			return fmt.Errorf("seed claude price: %w", err)
		}
	}
	if o.BalanceMicros > 0 {
		if err := billing.New(db).TopUp(ctx, orgID, o.BalanceMicros, "seed"); err != nil {
			return fmt.Errorf("seed balance: %w", err)
		}
	}
	return nil
}
