package usage

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func TestAggregateHourlyIsIdempotentAndRecomputes(t *testing.T) {
	d := testutil.NewMySQL(t)
	ctx := context.Background()
	h0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ins := func(id string, at time.Time, status, prompt, cachedPrompt, comp int, cost int64, cached bool, lat int) {
		t.Helper()
		if _, err := d.Exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, provider_id,
			prompt_tokens, cached_prompt_tokens, completion_tokens, cost_micros, cached, latency_ms, status, created_at)
			VALUES (?, 1, 1, 1, 'm', 1, ?, ?, ?, ?, ?, ?, ?, ?)`, id, prompt, cachedPrompt, comp, cost, cached, lat, status, at); err != nil {
			t.Fatal(err)
		}
	}
	ins("a", h0.Add(5*time.Minute), 200, 10, 8, 5, 100, false, 100)
	ins("b", h0.Add(50*time.Minute), 502, 0, 0, 0, 0, false, 300) // error
	ins("c", h0.Add(55*time.Minute), 499, 3, 1, 1, 10, false, 50) // client cancel: not an error
	ins("d", h0.Add(65*time.Minute), 200, 4, 0, 4, 40, true, 10)  // next hour, cached

	if err := Aggregate(ctx, d, h0, h0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := Aggregate(ctx, d, h0, h0.Add(3*time.Hour)); err != nil { // running it again must not double count
		t.Fatal(err)
	}
	type row struct {
		req, cached, errs               int
		in, inCached, out, cost, latSum int64
	}
	get := func(h time.Time) row {
		var r row
		if err := d.QueryRow(`SELECT requests, cached_requests, errors, tokens_in, tokens_in_cached, tokens_out, cost_micros, latency_ms_sum
			FROM usage_hourly WHERE hour = ?`, h).Scan(&r.req, &r.cached, &r.errs, &r.in, &r.inCached, &r.out, &r.cost, &r.latSum); err != nil {
			t.Fatalf("hour %v: %v", h, err)
		}
		return r
	}
	if r := get(h0); r != (row{3, 0, 1, 13, 9, 6, 110, 450}) {
		t.Fatalf("hour 10: %+v", r)
	}
	if r := get(h0.Add(time.Hour)); r != (row{1, 1, 0, 4, 0, 4, 40, 10}) {
		t.Fatalf("hour 11: %+v", r)
	}

	// a late event for an hour already aggregated shows up on the next run
	ins("e", h0.Add(58*time.Minute), 200, 1, 1, 1, 5, false, 20)
	Aggregate(ctx, d, h0, h0.Add(3*time.Hour))
	if r := get(h0); r.req != 4 || r.cost != 115 || r.inCached != 10 {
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
	d.Exec("INSERT INTO run_stops (run_id, key_id, cap_micros, stopped_at) VALUES ('old', 1, 1, ?), ('recent', 1, 1, ?)", old, recent)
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
	var stops string
	if d.QueryRow("SELECT GROUP_CONCAT(run_id) FROM run_stops").Scan(&stops); stops != "recent" {
		t.Fatalf("stopped tasks after the purge: %q", stops)
	}
	// history survives in the rollup after the details are gone
	d.QueryRow("SELECT COALESCE(SUM(requests),0) FROM usage_hourly").Scan(&hourly)
	if hourly != 3 {
		t.Fatalf("rollup must keep history, got %d", hourly)
	}
}

// insertMinutely adds one event per minute of the hour h, from minute from up to (not including) minute to.
// All of them share one rollup row. Each has 10 prompt tokens, 1 completion token and costs 5 micros.
func insertMinutely(t *testing.T, d *sql.DB, h time.Time, from, to int) {
	t.Helper()
	for m := from; m < to; m++ {
		at := h.Add(time.Duration(m) * time.Minute)
		if _, err := d.Exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, prompt_tokens,
			completion_tokens, cost_micros, latency_ms, status, created_at) VALUES (?, 1, 1, 1, 'm', 10, 1, 5, 100, 200, ?)`,
			at.Format(time.RFC3339), at); err != nil {
			t.Fatal(err)
		}
	}
}

// assertHour checks the rollup row of hour h against n events of insertMinutely.
func assertHour(t *testing.T, d *sql.DB, h time.Time, n int, when string) {
	t.Helper()
	var requests, in, out, cost, latency int
	if err := d.QueryRow(`SELECT requests, tokens_in, tokens_out, cost_micros, latency_ms_sum FROM usage_hourly WHERE hour = ?`, h).
		Scan(&requests, &in, &out, &cost, &latency); err != nil {
		t.Fatalf("%s: %v", when, err)
	}
	if requests != n || in != 10*n || out != n || cost != 5*n || latency != 100*n {
		t.Fatalf("%s: requests=%d in=%d out=%d cost=%d latency=%d, want %d requests", when, requests, in, out, cost, latency, n)
	}
}

func countEvents(t *testing.T, d *sql.DB) (n int) {
	t.Helper()
	if err := d.QueryRow("SELECT COUNT(*) FROM usage_events").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The retention limit falls into the middle of an hour. The purge used to cut there, and the backfill of the next
// start recomputed the hour from the half that was left: 60 requests became 30.
func TestPurgeDeletesWholeHoursOnly(t *testing.T) {
	d := testutil.NewMySQL(t)
	ctx := context.Background()
	h := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Hour)
	previous := h.Add(-time.Hour)
	insertMinutely(t, d, previous, 0, 60)
	insertMinutely(t, d, h, 0, 60)
	if err := Backfill(ctx, d); err != nil {
		t.Fatal(err)
	}
	n, err := PurgeEvents(ctx, d, time.Since(h.Add(30*time.Minute)))
	if err != nil || n != 60 || countEvents(t, d) != 60 {
		t.Fatalf("purged %d (err %v), %d left: want the whole older hour purged and the cut hour kept", n, err, countEvents(t, d))
	}
	if err := Backfill(ctx, d); err != nil { // what every gateway start does
		t.Fatal(err)
	}
	assertHour(t, d, previous, 60, "purged hour")
	assertHour(t, d, h, 60, "hour with the retention limit")
}

// A purge by an older version, or one that was interrupted, has already left the oldest hour with part of its events.
func TestBackfillKeepsAPartlyPurgedHour(t *testing.T) {
	d := testutil.NewMySQL(t)
	ctx := context.Background()
	h := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Hour)
	insertMinutely(t, d, h, 0, 60)
	insertMinutely(t, d, h.Add(time.Hour), 0, 20)
	if err := Backfill(ctx, d); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("DELETE FROM usage_events WHERE created_at < ?", h.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := Backfill(ctx, d); err != nil {
		t.Fatal(err)
	}
	assertHour(t, d, h, 60, "partly purged hour")
	assertHour(t, d, h.Add(time.Hour), 20, "next hour")
}

// A young database also starts in the middle of an hour, but there nothing was purged: everything must be counted,
// both when there is no rollup row yet and when the gateway stopped after writing one for part of the hour.
func TestBackfillCountsTheFirstHourOfAFreshDatabase(t *testing.T) {
	d := testutil.NewMySQL(t)
	ctx := context.Background()
	h := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Hour) // outside the 48 hours that are always recomputed
	insertMinutely(t, d, h, 30, 40)
	if err := Backfill(ctx, d); err != nil {
		t.Fatal(err)
	}
	assertHour(t, d, h, 10, "first start")
	insertMinutely(t, d, h, 40, 60)
	if err := Backfill(ctx, d); err != nil {
		t.Fatal(err)
	}
	assertHour(t, d, h, 30, "second start")
}
