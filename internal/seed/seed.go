// Package seed writes a minimal data set for development and demos: an organization, a project, an API key,
// two mock providers (one speaking the OpenAI protocol, one the Anthropic protocol) and model aliases with prices.
// It lets docker compose come up ready to call.
package seed

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ssliu1/llm-gateway/internal/auth"
	"github.com/ssliu1/llm-gateway/internal/billing"
)

// Options configures the development seed.
type Options struct {
	APIKey            string // plaintext key; if empty no key is created
	AgentKey          string // optional second key with a cap per agent task (demo mode only)
	MockBaseURL       string // mock provider address
	MockBaseURLClaude string // optional: separate mock instance for mock-claude, so it fails independently of mock-a
	DemoHistory       bool   // also create seven days of synthetic usage history (demo mode only)
	MockBaseURLB      string // optional second mock provider, added as a lower-priority backup for chat-default (failover demos)
	RPM, TPM          int
	BalanceMicros     int64 // initial balance credited to the demo org (once)
}

// Run is idempotent: running it repeatedly does not create duplicate data.
func Run(ctx context.Context, db *sql.DB, o Options) error {
	orgID, projectID, err := seedTenant(ctx, db)
	if err != nil {
		return err
	}
	if o.APIKey != "" {
		if err := seedAPIKey(ctx, db, projectID, o.APIKey, 0, o); err != nil {
			return err
		}
	}
	if o.AgentKey != "" {
		if err := seedAPIKey(ctx, db, projectID, o.AgentKey, agentTaskCapMicros, o); err != nil {
			return err
		}
	}
	if o.MockBaseURL != "" {
		if err := seedMockCatalog(ctx, db, o.MockBaseURL); err != nil {
			return err
		}
	}
	if o.MockBaseURL != "" && o.MockBaseURLB != "" {
		if err := seedBackupProvider(ctx, db, o.MockBaseURLB); err != nil {
			return err
		}
	}
	if o.MockBaseURLClaude != "" {
		if _, err := db.ExecContext(ctx, "UPDATE providers SET base_url = ? WHERE name = 'mock-claude'", o.MockBaseURLClaude); err != nil {
			return fmt.Errorf("point mock-claude at its own mock: %w", err)
		}
	}
	if o.DemoHistory {
		if err := SeedHistory(ctx, db, time.Now()); err != nil {
			return err
		}
	}
	if o.BalanceMicros > 0 {
		if err := billing.New(db).TopUp(ctx, orgID, o.BalanceMicros, "seed"); err != nil {
			return fmt.Errorf("seed balance: %w", err)
		}
	}
	return nil
}

// seedTenant creates the demo organization and project and returns their ids.
func seedTenant(ctx context.Context, db *sql.DB) (orgID, projectID int64, err error) {
	if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO orgs (name) VALUES ('demo')"); err != nil {
		return 0, 0, fmt.Errorf("seed orgs: %w", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT id FROM orgs WHERE name='demo'").Scan(&orgID); err != nil {
		return 0, 0, fmt.Errorf("seed: query org: %w", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO projects (org_id, name) VALUES (?, 'demo')", orgID); err != nil {
		return 0, 0, fmt.Errorf("seed projects: %w", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT id FROM projects WHERE org_id=? AND name='demo'", orgID).Scan(&projectID); err != nil {
		return 0, 0, fmt.Errorf("seed: query project: %w", err)
	}
	return orgID, projectID, nil
}

// agentTaskCapMicros is the cap per agent task of Options.AgentKey: 0.05 currency units.
const agentTaskCapMicros = 50_000

// seedAPIKey stores the hash of a demo key; the plaintext is never written to the database.
func seedAPIKey(ctx context.Context, db *sql.DB, projectID int64, key string, taskCapMicros int64, o Options) error {
	prefix := key
	if len(prefix) > 10 {
		prefix = prefix[:10]
	}
	_, err := db.ExecContext(ctx,
		`INSERT IGNORE INTO api_keys (project_id, key_hash, prefix, rpm, tpm, run_budget_micros) VALUES (?, ?, ?, ?, ?, ?)`,
		projectID, auth.Hash(key), prefix, o.RPM, o.TPM, taskCapMicros)
	if err != nil {
		return fmt.Errorf("seed api_keys: %w", err)
	}
	return nil
}

// seedMockCatalog creates two mock providers (the second speaks the Anthropic protocol to demo conversion),
// the demo model aliases with one route each, and demo prices.
func seedMockCatalog(ctx context.Context, db *sql.DB, baseURL string) error {
	for _, p := range []struct{ name, kind string }{{"mock-a", "mock"}, {"mock-claude", "anthropic"}} {
		if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO providers (name, kind, base_url) VALUES (?, ?, ?)", p.name, p.kind, baseURL); err != nil {
			return fmt.Errorf("seed provider %s: %w", p.name, err)
		}
	}
	models := []struct{ alias, desc, provider, upstream string }{
		{"chat-default", "Default chat model (mock)", "mock-a", "mock-chat"},
		{"embed-default", "Default embedding model (mock)", "mock-a", "mock-embed"},
		{"rerank-default", "Default rerank model (mock)", "mock-a", "mock-rerank"},
		{"claude-default", "Anthropic-protocol demo (mock)", "mock-claude", "claude-mock-1"},
		// Vectors that reflect shared words; the semantic cache needs an embedding where similar texts are close.
		{"embed-lexical", "Lexical embedding for the semantic cache (mock)", "mock-a", "mock-embed-lexical"},
	}
	for _, m := range models {
		if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO models (alias, description) VALUES (?, ?)", m.alias, m.desc); err != nil {
			return fmt.Errorf("seed model %s: %w", m.alias, err)
		}
		// Only add the route when the alias has none yet, so the seed never overrides routes edited in the console.
		if _, err := db.ExecContext(ctx, `INSERT INTO model_routes (model_id, provider_id, upstream_model, priority, weight)
			SELECT m.id, p.id, ?, 0, 1 FROM models m, providers p
			WHERE m.alias = ? AND p.name = ?
			  AND NOT EXISTS (SELECT 1 FROM model_routes r WHERE r.model_id = m.id)`, m.upstream, m.alias, m.provider); err != nil {
			return fmt.Errorf("seed route of %s: %w", m.alias, err)
		}
	}
	return seedPrices(ctx, db)
}

// seedPrices inserts demo prices (micro-units per million tokens) once per provider.
func seedPrices(ctx context.Context, db *sql.DB) error {
	var existing int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM prices").Scan(&existing); err != nil {
		return fmt.Errorf("count prices: %w", err)
	}
	if existing == 0 {
		if _, err := db.ExecContext(ctx, `INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros)
			SELECT p.id, v.m, v.i, v.o FROM providers p,
			  (SELECT 'mock-chat' m, 500000 i, 1500000 o UNION ALL SELECT 'mock-embed', 100000, 0 UNION ALL SELECT 'mock-rerank', 100000, 0) v
			WHERE p.name = 'mock-a'`); err != nil {
			return fmt.Errorf("seed prices: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros)
		SELECT p.id, 'claude-mock-1', 3000000, 15000000 FROM providers p
		WHERE p.name = 'mock-claude' AND NOT EXISTS (SELECT 1 FROM prices x WHERE x.provider_id = p.id)`); err != nil {
		return fmt.Errorf("seed claude price: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros)
		SELECT p.id, 'mock-embed-lexical', 100000, 0 FROM providers p
		WHERE p.name = 'mock-a' AND NOT EXISTS (SELECT 1 FROM prices x WHERE x.provider_id = p.id AND x.upstream_model = 'mock-embed-lexical')`); err != nil {
		return fmt.Errorf("seed lexical embedding price: %w", err)
	}
	return nil
}

// seedBackupProvider adds a second mock provider as the priority-1 backup of chat-default, with the same price as
// the primary, so an outage of the primary visibly moves traffic to the backup.
func seedBackupProvider(ctx context.Context, db *sql.DB, baseURL string) error {
	if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO providers (name, kind, base_url) VALUES ('mock-b', 'mock', ?)", baseURL); err != nil {
		return fmt.Errorf("seed provider mock-b: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO model_routes (model_id, provider_id, upstream_model, priority, weight)
		SELECT m.id, p.id, 'mock-chat', 1, 1 FROM models m, providers p
		WHERE m.alias = 'chat-default' AND p.name = 'mock-b'
		  AND NOT EXISTS (SELECT 1 FROM model_routes r WHERE r.model_id = m.id AND r.provider_id = p.id)`); err != nil {
		return fmt.Errorf("seed route of mock-b: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros)
		SELECT b.id, 'mock-chat', 500000, 1500000 FROM providers b
		WHERE b.name = 'mock-b' AND NOT EXISTS (SELECT 1 FROM prices x WHERE x.provider_id = b.id)`); err != nil {
		return fmt.Errorf("seed price of mock-b: %w", err)
	}
	return nil
}
