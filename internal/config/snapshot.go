// Package config 管理网关的配置快照。
//
// 配置（Key、供应商、模型路由）存在 MySQL，启动时整体加载成一个不可变的 Snapshot，
// 放进 atomic.Pointer；请求路径只读这个指针，不加锁、不查库。
// 要更新配置时构造一个新的 Snapshot，再整体替换指针（v0.3 加入热更新）。
package config

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"sync/atomic"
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
	Allowlist           map[string]bool // nil 表示不限制模型
	Disabled            bool
}

// ModelAllowed 判断这个 Key 能不能用某个模型别名。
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
	Priority      int // 越小越优先
	Weight        int
}

// Snapshot 一经创建就不再修改（只读），所以多个 goroutine 并发读取是安全的。
type Snapshot struct {
	Version   int64
	Keys      map[string]*APIKey  // key_hash -> Key
	Providers map[int64]*Provider // provider_id -> Provider（只含启用的）
	Routes    map[string][]Route  // 模型别名 -> 路由，按 priority 升序
}

// Holder 保存当前快照。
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

// Load 从 MySQL 读取全部配置，构造新快照。
func Load(ctx context.Context, db *sql.DB) (*Snapshot, error) {
	s := &Snapshot{
		Keys:      map[string]*APIKey{},
		Providers: map[int64]*Provider{},
		Routes:    map[string][]Route{},
	}
	if err := db.QueryRowContext(ctx, "SELECT version FROM config_version WHERE id = 1").Scan(&s.Version); err != nil {
		return nil, fmt.Errorf("读取配置版本: %w", err)
	}

	rows, err := db.QueryContext(ctx, `
		SELECT k.id, k.project_id, p.org_id, k.key_hash, k.prefix, k.rpm, k.tpm, k.max_concurrency,
		       k.daily_budget_micros, k.monthly_budget_micros, k.model_allowlist, k.disabled
		FROM api_keys k JOIN projects p ON p.id = k.project_id`)
	if err != nil {
		return nil, fmt.Errorf("读取 api_keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k APIKey
		var hash string
		var allow sql.NullString
		if err := rows.Scan(&k.ID, &k.ProjectID, &k.OrgID, &hash, &k.Prefix, &k.RPM, &k.TPM, &k.MaxConcurrency,
			&k.DailyBudgetMicros, &k.MonthlyBudgetMicros, &allow, &k.Disabled); err != nil {
			return nil, fmt.Errorf("扫描 api_keys: %w", err)
		}
		if allow.Valid && allow.String != "" {
			var list []string
			if err := json.Unmarshal([]byte(allow.String), &list); err != nil {
				return nil, fmt.Errorf("解析 key %d 的 model_allowlist: %w", k.ID, err)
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
		return nil, fmt.Errorf("读取 providers: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var p Provider
		if err := prows.Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.Secret, &p.Enabled); err != nil {
			return nil, fmt.Errorf("扫描 providers: %w", err)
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
		return nil, fmt.Errorf("读取 model_routes: %w", err)
	}
	defer rrows.Close()
	for rrows.Next() {
		var alias string
		var r Route
		if err := rrows.Scan(&alias, &r.ProviderID, &r.UpstreamModel, &r.Priority, &r.Weight); err != nil {
			return nil, fmt.Errorf("扫描 model_routes: %w", err)
		}
		if _, ok := s.Providers[r.ProviderID]; !ok {
			continue // 供应商被禁用，路由跳过
		}
		s.Routes[alias] = append(s.Routes[alias], r)
	}
	for alias := range s.Routes {
		rs := s.Routes[alias]
		sort.SliceStable(rs, func(i, j int) bool { return rs[i].Priority < rs[j].Priority })
	}
	return s, rrows.Err()
}
