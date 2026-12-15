package usage

import (
	"context"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func TestAggregateHourlyIsIdempotentAndRecomputes(t *testing.T) {
	d := testutil.NewMySQL(t)
	ctx := context.Background()
	h0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ins := func(id string, at time.Time, status, prompt, comp int, cost int64, cached bool, lat int) {
		t.Helper()
		if _, err := d.Exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, provider_id,
			prompt_tokens, completion_tokens, cost_micros, cached, latency_ms, status, created_at)
			VALUES (?, 1, 1, 1, 'm', 1, ?, ?, ?, ?, ?, ?, ?)`, id, prompt, comp, cost, cached, lat, status, at); err != nil {
			t.Fatal(err)
		}
	}
	ins("a", h0.Add(5*time.Minute), 200, 10, 5, 100, false, 100)
	ins("b", h0.Add(50*time.Minute), 502, 0, 0, 0, false, 300) // error
	ins("c", h0.Add(55*time.Minute), 499, 3, 1, 10, false, 50) // client cancel: not an error
	ins("d", h0.Add(65*time.Minute), 200, 4, 4, 40, true, 10)  // next hour, cached

	if err := Aggregate(ctx, d, h0, h0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := Aggregate(ctx, d, h0, h0.Add(3*time.Hour)); err != nil { // running it again must not double count
		t.Fatal(err)
	}
	type row struct {
		req, cached, errs     int
		in, out, cost, latSum int64
	}
	get := func(h time.Time) row {
		var r row
		if err := d.QueryRow(`SELECT requests, cached_requests, errors, tokens_in, tokens_out, cost_micros, latency_ms_sum
			FROM usage_hourly WHERE hour = ?`, h).Scan(&r.req, &r.cached, &r.errs, &r.in, &r.out, &r.cost, &r.latSum); err != nil {
			t.Fatalf("hour %v: %v", h, err)
		}
		return r
	}
	if r := get(h0); r != (row{3, 0, 1, 13, 6, 110, 450}) {
		t.Fatalf("hour 10: %+v", r)
	}
	if r := get(h0.Add(time.Hour)); r != (row{1, 1, 0, 4, 4, 40, 10}) {
		t.Fatalf("hour 11: %+v", r)
	}

	// a late event for an hour already aggregated shows up on the next run
	ins("e", h0.Add(58*time.Minute), 200, 1, 1, 5, false, 20)
	Aggregate(ctx, d, h0, h0.Add(3*time.Hour))
	if r := get(h0); r.req != 4 || r.cost != 115 {
		t.Fatalf("late event not picked up: %+v", r)
	}
}

func TestBackfillAndPurge(t *testing.T) {
	d := testutil.NewMySQL(t)
	ctx := context.Background()
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	recent := time.Now().UTC().Add(-time.Hour)
	for i, at := range []time.Time{old, old, recent} {
		d.Exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, status, created_at)
			VALUES (?, 1, 1, 1, 'm', 200, ?)`, string(rune('a'+i)), at)
	}
	if err := Backfill(ctx, d); err != nil {
		t.Fatal(err)
	}
	var hourly int
	d.QueryRow("SELECT COALESCE(SUM(requests),0) FROM usage_hourly").Scan(&hourly)
	if hourly != 3 {
		t.Fatalf("backfill must cover old events too, got %d", hourly)
	}
	n, err := PurgeEvents(ctx, d, 90*24*time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("purged=%d err=%v", n, err)
	}
	// history survives in the rollup after the details are gone
	d.QueryRow("SELECT COALESCE(SUM(requests),0) FROM usage_hourly").Scan(&hourly)
	if hourly != 3 {
		t.Fatalf("rollup must keep history, got %d", hourly)
	}
}
