package seed

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand"
	"time"

	"github.com/ssliu1/llm-gateway/internal/auth"
)

// HistoryOrg is the name of the synthetic organization that owns the demo history. Everything generated here belongs
// to it, so synthetic usage is easy to tell apart from real traffic (filter by organization on the Usage page).
const HistoryOrg = "demo-history"

// historyDays is how far back the demo history reaches: a month, so the 7-day and 30-day views are full and the 7-day
// view also has a previous period to compare with.
const historyDays = 30

// histRow is one synthetic row of the hourly rollup (usage_hourly): the requests of one hour for one model on one
// provider. Provider "" means answered from the cache.
type histRow struct {
	hour       time.Time
	model      string
	provider   string
	requests   int64
	cached     int64
	tokensIn   int64
	tokensOut  int64
	costMicros int64
	errors     int64
	latencySum int64
}

// history prices in micro-units per million tokens, the same as the demo catalog.
var historyPrices = map[string][2]float64{
	"chat-default":   {500000, 1500000},
	"embed-default":  {100000, 0},
	"rerank-default": {100000, 0},
	"claude-default": {3000000, 15000000},
}

// SeedHistory fills the last month with synthetic usage so the dashboards are full in a demo: a day and night
// rhythm, a quieter weekend, two error spikes and one provider outage during which mock-a fails and mock-b serves the
// chat traffic. It does nothing if the history already exists.
//
// Why rollup rows and not individual requests: at the rate of the demo traffic generator a month would be millions
// of rows, while the dashboards only read the hourly rollup anyway. The consequence is that this history has no
// request details: it shows in the Overview and Usage summaries but not in the request list, the live view or the
// latency percentiles.
//
// The rows belong to the HistoryOrg organization (and a disabled key), so they are easy to tell apart from real
// traffic and never mix into the real organizations. It is meant for demo mode only; the caller decides (see
// SEED_DEMO_HISTORY). The numbers describe nothing real and must never be quoted as measurements.
func SeedHistory(ctx context.Context, db *sql.DB, now time.Time) error {
	var existing int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM orgs WHERE name = ?", HistoryOrg).Scan(&existing); err != nil {
		return fmt.Errorf("check demo history: %w", err)
	}
	if existing > 0 {
		return nil
	}
	ids := map[string]int64{"": 0}
	for _, name := range []string{"mock-a", "mock-b", "mock-claude"} {
		var id int64
		if err := db.QueryRowContext(ctx, "SELECT id FROM providers WHERE name = ?", name).Scan(&id); err != nil {
			// The providers come from the dev seed; without them there is nothing meaningful to attribute history to.
			return fmt.Errorf("demo history needs provider %s: %w", name, err)
		}
		ids[name] = id
	}
	_, _, keyID, err := createHistoryTenant(ctx, db)
	if err != nil {
		return err
	}
	rows := GenerateHistory(now.UTC(), rand.New(rand.NewSource(20240607)))
	const batch = 500
	for start := 0; start < len(rows); start += batch {
		end := min(start+batch, len(rows))
		if err := insertHistoryBatch(ctx, db, rows[start:end], ids, keyID); err != nil {
			return err
		}
	}
	return nil
}

// createHistoryTenant creates the synthetic organization, project and a disabled key (the key only exists because
// usage rows reference a key; its plaintext is not known to anyone and it is disabled).
func createHistoryTenant(ctx context.Context, db *sql.DB) (orgID, projectID, keyID int64, err error) {
	res, err := db.ExecContext(ctx, "INSERT INTO orgs (name) VALUES (?)", HistoryOrg)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("create demo history org: %w", err)
	}
	orgID, _ = res.LastInsertId()
	res, err = db.ExecContext(ctx, "INSERT INTO projects (org_id, name) VALUES (?, 'history')", orgID)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("create demo history project: %w", err)
	}
	projectID, _ = res.LastInsertId()
	res, err = db.ExecContext(ctx, `INSERT INTO api_keys (project_id, key_hash, prefix, disabled) VALUES (?, ?, 'sk-hist-', 1)`,
		projectID, auth.Hash(fmt.Sprintf("demo-history-placeholder-%d", orgID)))
	if err != nil {
		return 0, 0, 0, fmt.Errorf("create demo history key: %w", err)
	}
	keyID, _ = res.LastInsertId()
	return orgID, projectID, keyID, nil
}

func insertHistoryBatch(ctx context.Context, db *sql.DB, rows []histRow, ids map[string]int64, keyID int64) error {
	query := `INSERT INTO usage_hourly (hour, key_id, model_alias, provider_id, requests, cached_requests, tokens_in, tokens_out,
		cost_micros, errors, latency_ms_sum) VALUES `
	args := make([]any, 0, len(rows)*11)
	for i, r := range rows {
		if i > 0 {
			query += ","
		}
		query += "(?,?,?,?,?,?,?,?,?,?,?)"
		args = append(args, r.hour, keyID, r.model, ids[r.provider], r.requests, r.cached, r.tokensIn, r.tokensOut,
			r.costMicros, r.errors, r.latencySum)
	}
	if _, err := db.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("insert demo history: %w", err)
	}
	return nil
}

// load returns how busy the gateway is at a moment, between about 0.1 (night) and 1 (afternoon peak), lower at weekends.
func load(t time.Time) float64 {
	h := float64(t.Hour()) + float64(t.Minute())/60
	day := 0.55 - 0.45*math.Cos((h-3)/24*2*math.Pi) // lowest at 03:00, highest at 15:00
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
		day *= 0.6
	}
	return day
}

// modelShare is the share of requests per model alias.
var modelShare = []struct {
	model, provider, upstream string
	share                     float64
}{
	{"chat-default", "mock-a", "mock-chat", 0.62},
	{"claude-default", "mock-claude", "claude-mock-1", 0.15},
	{"embed-default", "mock-a", "mock-embed", 0.16},
	{"rerank-default", "mock-a", "mock-rerank", 0.07},
}

// GenerateHistory builds the synthetic hourly rows for the last historyDays days, oldest first. It is a pure function
// of (now, rnd), which makes it testable.
func GenerateHistory(now time.Time, rnd *rand.Rand) []histRow {
	end := now.Truncate(time.Hour)
	start := end.Add(-historyDays * 24 * time.Hour)
	day := func(back int, hour int) time.Time {
		return end.Add(-time.Duration(back) * 24 * time.Hour).Truncate(24 * time.Hour).Add(time.Duration(hour) * time.Hour)
	}
	spikes := []time.Time{day(5, 20), day(1, 11)} // two hours with many upstream errors
	outage := day(3, 14)                          // mock-a fails from here; mock-b takes over chat for the next hours

	var out []histRow
	for h := start; h.Before(end); h = h.Add(time.Hour) {
		total := (30 + 5800*load(h.Add(30*time.Minute))) * (0.9 + 0.2*rnd.Float64())
		spike := h.Equal(spikes[0]) || h.Equal(spikes[1])
		for _, m := range modelShare {
			n := int64(total * m.share)
			if n == 0 {
				continue
			}
			cached := int64(float64(n) * (0.10 + 0.04*rnd.Float64()))
			if m.model == "claude-default" {
				cached = 0 // the demo only caches deterministic chat and embeddings
			}
			provider := m.provider
			errRate := 0.004 + 0.004*rnd.Float64() // a few client and upstream errors all the time
			if spike {
				errRate = 0.15 + 0.1*rnd.Float64()
			}
			// The outage: in the first hour part of mock-a's chat requests fail before the breaker opens, then mock-b
			// serves chat for the next hour; mock-a's other models keep failing for a short while only.
			upstream := n - cached // requests that actually went to a provider
			var viaB int64
			switch {
			case m.model == "chat-default" && h.Equal(outage):
				errRate, viaB = 0.18, upstream*4/10
			case m.model == "chat-default" && h.Equal(outage.Add(time.Hour)):
				viaB = upstream
			case m.model == "chat-default" && h.Equal(outage.Add(2*time.Hour)):
				viaB = upstream / 5
			case m.provider == "mock-a" && h.Equal(outage):
				errRate = 0.12
			}
			// The last argument is the average latency in ms, close to what the mocks of the demo take.
			for _, r := range []histRow{
				makeRow(h, m.model, "mock-b", viaB, 0, 0.004, rnd, 800),
				makeRow(h, m.model, provider, upstream-viaB, 0, errRate, rnd, 700),
				makeRow(h, m.model, "", cached, cached, 0, rnd, 1),
			} {
				if r.requests > 0 {
					out = append(out, r)
				}
			}
		}
	}
	return out
}

func makeRow(h time.Time, model, provider string, n, cached int64, errRate float64, rnd *rand.Rand, avgLatency int64) histRow {
	r := histRow{hour: h, model: model, provider: provider, requests: n, cached: cached}
	if n <= 0 {
		return r
	}
	r.errors = int64(float64(n) * errRate)
	r.tokensIn = n * (20 + int64(rnd.Intn(16)))
	if model == "chat-default" || model == "claude-default" {
		r.tokensOut = n * 20
	}
	r.latencySum = n * (avgLatency + int64(rnd.Intn(int(avgLatency/5)+4)))
	if cached == 0 {
		p := historyPrices[model]
		ok := float64(n - r.errors) // failed requests are not billed
		r.costMicros = int64(math.Ceil((ok*float64(r.tokensIn)/float64(n)*p[0] + ok*float64(r.tokensOut)/float64(n)*p[1]) / 1e6))
	}
	return r
}
