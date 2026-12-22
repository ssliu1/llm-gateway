package admin

import (
	"testing"
	"time"
)

func TestTasks(t *testing.T) {
	e := newEnv(t)
	var org, proj struct{ ID int64 }
	e.do("POST", "/admin/api/orgs", map[string]string{"name": "Acme"}, &org)
	e.do("POST", "/admin/api/projects", map[string]any{"org_id": org.ID, "name": "web"}, &proj)
	var k struct{ Key keyView }
	e.do("POST", "/admin/api/keys", map[string]any{"project_id": proj.ID, "run_budget_micros": 500}, &k)
	if k.Key.RunBudgetMicros != 500 {
		t.Fatalf("cap of the new key: %d", k.Key.RunBudgetMicros)
	}
	if st := e.do("PATCH", "/admin/api/keys/"+itoa(k.Key.ID), map[string]any{"run_budget_micros": -1}, nil); st != 400 {
		t.Fatalf("a negative cap: %d", st)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	const refusedAtOnce = "cccc-1767225600000"
	start := now.Add(-26 * time.Hour)
	long := "aaaa-" + itoa(start.UnixMilli()) // began before the range that is asked for
	event := func(id, runID string, at time.Time, cost int) {
		t.Helper()
		if _, err := e.srv.DB.Exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, prompt_tokens,
			cached_prompt_tokens, completion_tokens, cost_micros, status, run_id, created_at) VALUES (?, ?, ?, ?, 'm', 10, 8, 5, ?, 200, ?, ?)`,
			id, k.Key.ID, proj.ID, org.ID, cost, runID, at); err != nil {
			t.Fatal(err)
		}
	}
	event("1", long, start, 100)
	event("2", long, now.Add(-time.Minute), 390)
	event("3", "bbbb-1767225600000", now.Add(-2*time.Minute), 7)
	event("4", "", now, 7)                                         // belongs to no task
	event("5", "dddd-1767225600000", now.Add(-30*24*time.Hour), 7) // long over
	for _, id := range []string{long, refusedAtOnce} {
		if _, err := e.srv.DB.Exec("INSERT INTO run_stops (run_id, key_id, cap_micros, stopped_at) VALUES (?, ?, 500, ?)", id, k.Key.ID, now); err != nil {
			t.Fatal(err)
		}
	}

	var got struct {
		Total int
		Items []taskView
	}
	if st := e.do("GET", "/admin/api/tasks", nil, &got); st != 200 || got.Total != 3 || len(got.Items) != 3 {
		t.Fatalf("status %d: %+v", st, got)
	}
	want := taskView{RunID: long, KeyID: k.Key.ID, KeyPrefix: k.Key.Prefix, StartedAt: start, LastAt: now, Requests: 2,
		TokensIn: 20, TokensInCached: 16, TokensOut: 10, CostMicros: 490, CapMicros: 500, Stopped: true}
	if got.Items[0] != want {
		t.Errorf("got  %+v\nwant %+v", got.Items[0], want)
	}
	if x := got.Items[1]; x.RunID != refusedAtOnce || x.Requests != 0 || x.CostMicros != 0 || !x.Stopped {
		t.Errorf("a task that was refused at once: %+v", x)
	}
	if x := got.Items[2]; x.Requests != 1 || x.CostMicros != 7 || x.Stopped {
		t.Errorf("a task within its cap: %+v", x)
	}
	if e.do("GET", "/admin/api/tasks?limit=1&offset=2", nil, &got); got.Total != 3 || len(got.Items) != 1 || got.Items[0].Requests != 1 {
		t.Errorf("third page: %+v", got)
	}

	var calls struct{ Total int }
	if e.do("GET", "/admin/api/usage/events?run_id="+long, nil, &calls); calls.Total != 2 {
		t.Errorf("calls of the task: %d, want 2, also the one before the default range", calls.Total)
	}

	// With a higher cap the task can go on.
	e.do("PATCH", "/admin/api/keys/"+itoa(k.Key.ID), map[string]any{"run_budget_micros": 501}, nil)
	if e.do("GET", "/admin/api/tasks", nil, &got); got.Items[0].Stopped || got.Items[0].CapMicros != 501 {
		t.Errorf("after raising the cap: %+v", got.Items[0])
	}
}
