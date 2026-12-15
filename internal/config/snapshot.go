// Package config manages the gateway's configuration snapshot.
//
// Configuration (keys, providers, model routes) lives in MySQL. At startup it is loaded as one immutable Snapshot
// stored in an atomic.Pointer; the request path only reads that pointer, with no locks and no database queries.
// To update the configuration, build a new Snapshot and replace the pointer as a whole (hot reload arrives in v0.3).
package config

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"sync/atomic"

	"github.com/ssliu1/llm-gateway/internal/billing"
)

type APIKey struct {
	ID                  int64
	ProjectID           int64
	OrgID               int64
	Prefix              string
	RPM                 int
	TPM                 int
	MaxConcurrency      int
	DailyBudgetMicros   int64
	MonthlyBudgetMicros int64
	Allowlist           map[string]bool // nil means no model restriction
	Disabled            bool
}

// ModelAllowed reports whether this key may use the given model alias.
func (k *APIKey) ModelAllowed(alias string) bool {
	return k.Allowlist == nil || k.Allowlist[alias]
}

type Provider struct {
	ID      int64
	Name    string
	Kind    string // openai_compat | anthropic | mock
	BaseURL string
	Secret  string
	Enabled bool
}

type Route struct {
	ProviderID    int64
	UpstreamModel string
	Priority      int // lower value means higher priority
	Weight        int
}

// A Snapshot is never modified after creation (read-only), so concurrent reads from many goroutines are safe.
type Snapshot struct {
	Version   int64
	Keys      map[string]*APIKey  // key_hash -> Key
	Providers map[int64]*Provider // provider_id -> Provider (enabled ones only)
	Routes    map[string][]Route  // model alias -> routes, ascending by priority
	Prices    map[PriceKey]billing.Price
}

// PriceKey identifies the price of one upstream model at one provider.
type PriceKey struct {
	ProviderID    int64
	UpstreamModel string
}

// Holder stores the current snapshot.
type Holder struct {
	p atomic.Pointer[Snapshot]
}

func NewHolder(s *Snapshot) *Holder {
	h := &Holder{}
	h.p.Store(s)
	return h
}

func (h *Holder) Load() *Snapshot   { return h.p.Load() }
func (h *Holder) Store(s *Snapshot) { h.p.Store(s) }

// Decrypter turns a stored credential into the plaintext used for upstream calls.
type Decrypter func(stored string) (string, error)

// Load reads all configuration from MySQL and builds a new snapshot. Credentials are taken as stored
// (plaintext); production code uses LoadWith to decrypt them.
func Load(ctx context.Context, db *sql.DB) (*Snapshot, error) { return LoadWith(ctx, db, nil) }

// LoadWith is Load with credential decryption. The plaintext only ever lives in the in-memory snapshot.
func LoadWith(ctx context.Context, db *sql.DB, dec Decrypter) (*Snapshot, error) {
	s := &Snapshot{
		Keys:      map[string]*APIKey{},
		Providers: map[int64]*Provider{},
		Routes:    map[string][]Route{},
		Prices:    map[PriceKey]billing.Price{},
	}
	if err := db.QueryRowContext(ctx, "SELECT version FROM config_version WHERE id = 1").Scan(&s.Version); err != nil {
		return nil, fmt.Errorf("read config version: %w", err)
	}

	rows, err := db.QueryContext(ctx, `
		SELECT k.id, k.project_id, p.org_id, k.key_hash, k.prefix, k.rpm, k.tpm, k.max_concurrency,
		       k.daily_budget_micros, k.monthly_budget_micros, k.model_allowlist, k.disabled
		FROM api_keys k JOIN projects p ON p.id = k.project_id`)
	if err != nil {
		return nil, fmt.Errorf("read api_keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k APIKey
		var hash string
		var allow sql.NullString
		if err := rows.Scan(&k.ID, &k.ProjectID, &k.OrgID, &hash, &k.Prefix, &k.RPM, &k.TPM, &k.MaxConcurrency,
			&k.DailyBudgetMicros, &k.MonthlyBudgetMicros, &allow, &k.Disabled); err != nil {
			return nil, fmt.Errorf("scan api_keys: %w", err)
		}
		if allow.Valid && allow.String != "" {
			var list []string
			if err := json.Unmarshal([]byte(allow.String), &list); err != nil {
				return nil, fmt.Errorf("parse model_allowlist of key %d: %w", k.ID, err)
			}
			if len(list) > 0 {
				k.Allowlist = map[string]bool{}
				for _, m := range list {
					k.Allowlist[m] = true
				}
			}
		}
		s.Keys[hash] = &k
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	prows, err := db.QueryContext(ctx, "SELECT id, name, kind, base_url, COALESCE(secret_enc,''), enabled FROM providers WHERE enabled = 1")
	if err != nil {
		return nil, fmt.Errorf("read providers: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var p Provider
		if err := prows.Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.Secret, &p.Enabled); err != nil {
			return nil, fmt.Errorf("scan providers: %w", err)
		}
		if dec != nil {
			plain, err := dec(p.Secret)
			if err != nil {
				return nil, fmt.Errorf("decrypt credential of provider %q: %w", p.Name, err)
			}
			p.Secret = plain
		}
		s.Providers[p.ID] = &p
	}
	if err := prows.Err(); err != nil {
		return nil, err
	}

	rrows, err := db.QueryContext(ctx, `
		SELECT m.alias, r.provider_id, r.upstream_model, r.priority, r.weight
		FROM model_routes r JOIN models m ON m.id = r.model_id
		WHERE r.enabled = 1 ORDER BY m.alias, r.priority, r.id`)
	if err != nil {
		return nil, fmt.Errorf("read model_routes: %w", err)
	}
	defer rrows.Close()
	for rrows.Next() {
		var alias string
		var r Route
		if err := rrows.Scan(&alias, &r.ProviderID, &r.UpstreamModel, &r.Priority, &r.Weight); err != nil {
			return nil, fmt.Errorf("scan model_routes: %w", err)
		}
		if _, ok := s.Providers[r.ProviderID]; !ok {
			continue // provider is disabled, skip the route
		}
		s.Routes[alias] = append(s.Routes[alias], r)
	}
	// Prices: rows are read oldest first so a newer effective_from overrides an older one; future prices are ignored.
	pricerows, err := db.QueryContext(ctx, `SELECT provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros
		FROM prices WHERE effective_from <= UTC_TIMESTAMP(3) ORDER BY effective_from, id`)
	if err != nil {
		return nil, fmt.Errorf("read prices: %w", err)
	}
	defer pricerows.Close()
	for pricerows.Next() {
		var k PriceKey
		var pr billing.Price
		if err := pricerows.Scan(&k.ProviderID, &k.UpstreamModel, &pr.InputPerMtok, &pr.OutputPerMtok); err != nil {
			return nil, fmt.Errorf("scan prices: %w", err)
		}
		s.Prices[k] = pr
	}
	if err := pricerows.Err(); err != nil {
		return nil, err
	}
	for alias := range s.Routes {
		rs := s.Routes[alias]
		sort.SliceStable(rs, func(i, j int) bool { return rs[i].Priority < rs[j].Priority })
	}
	return s, rrows.Err()
}
