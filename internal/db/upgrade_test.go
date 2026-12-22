package db_test

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/ssliu1/llm-gateway/internal/db"
	"github.com/ssliu1/llm-gateway/internal/testutil"
	"github.com/ssliu1/llm-gateway/migrations"
)

// A database that is in use at 0004 gets 0005 and 0006. The old rows keep every value, and the new columns say "nothing":
// no price for cached input, no cap, no task.
func TestUpgradeKeepsOldRows(t *testing.T) {
	d := testutil.NewEmptyMySQL(t)
	exec := func(query string) {
		t.Helper()
		if _, err := d.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	old := fstest.MapFS{}
	for _, name := range []string{"0001_init.sql", "0002_billing.sql", "0003_admin.sql", "0004_balance_redis.sql"} {
		body, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		old[name] = &fstest.MapFile{Data: body}
	}
	if err := db.Migrate(t.Context(), d, old); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO api_keys (project_id, key_hash, prefix, rpm, tpm, max_concurrency, daily_budget_micros, monthly_budget_micros, model_allowlist, disabled)
		VALUES (1, 'a', 'sk-gw-a', 1, 2, 3, 4, 5, '["m"]', 1), (1, 'b', 'sk-gw-b', 0, 0, 0, 0, 0, NULL, 0)`)
	exec(`INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros) VALUES (1, 'm', 6, 7), (2, 'm', 0, 0)`)
	exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, provider_id, upstream_model, prompt_tokens, completion_tokens, cost_micros, cached, latency_ms, ttft_ms, status)
		VALUES ('r1', 1, 1, 1, 'm', 1, 'm', 8, 9, 10, 0, 11, 12, 200), ('r2', 1, 1, 1, 'm', 1, 'm', 8, 9, 0, 1, 1, 0, 200)`)
	exec(`INSERT INTO usage_hourly (hour, key_id, model_alias, provider_id, requests, cached_requests, tokens_in, tokens_out, cost_micros, errors, latency_ms_sum)
		VALUES ('2026-12-01 10:00:00', 1, 'm', 1, 2, 1, 16, 18, 10, 0, 12)`)

	// Every column of every old row, as text. The list of columns is taken now, so the new ones are not in it.
	tables := []string{"api_keys", "prices", "usage_events", "usage_hourly"}
	columns := map[string]string{}
	for _, table := range tables {
		var list string
		if err := d.QueryRow(`SELECT GROUP_CONCAT('COALESCE(CAST(', column_name, ' AS CHAR), "NULL")' ORDER BY ordinal_position)
			FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ?`, table).Scan(&list); err != nil {
			t.Fatal(err)
		}
		columns[table] = list
	}
	content := func(table string) (all string) {
		t.Helper()
		rows, err := d.Query("SELECT CONCAT_WS(' | ', " + columns[table] + ") AS line FROM " + table + " ORDER BY line")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			all += line + "\n"
		}
		return all
	}
	before := map[string]string{}
	for _, table := range tables {
		before[table] = content(table)
	}

	if err := db.Migrate(t.Context(), d, migrations.FS); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	for _, table := range tables {
		if got := content(table); got != before[table] || got == "" {
			t.Errorf("%s changed\nbefore:\n%safter:\n%s", table, before[table], got)
		}
	}
	for query, want := range map[string]int{
		"SELECT COUNT(*) FROM api_keys WHERE run_budget_micros = 0":                                             2,
		"SELECT COUNT(*) FROM prices WHERE cached_input_per_mtok_micros IS NULL":                                2,
		"SELECT COUNT(*) FROM usage_events WHERE cached_prompt_tokens = 0 AND run_id = ''":                      2,
		"SELECT COUNT(*) FROM usage_hourly WHERE tokens_in_cached = 0":                                          1,
		"SELECT COUNT(*) FROM run_stops":                                                                        0,
		"SELECT COUNT(*) FROM schema_migrations WHERE name IN ('0005_cached_input.sql', '0006_run_budget.sql')": 2,
	} {
		var n int
		if err := d.QueryRow(query).Scan(&n); err != nil || n != want {
			t.Errorf("%s: %d (%v), want %d", query, n, err, want)
		}
	}
}
