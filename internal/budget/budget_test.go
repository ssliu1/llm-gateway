package budget

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

const runA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func newStore(t *testing.T, idle, holdTTL time.Duration) (*Store, *redis.Client, *sql.DB) {
	rdb, d := testutil.NewRedis(t), testutil.NewMySQL(t)
	return New(rdb, d, idle, holdTTL), rdb, d
}

// hold makes a call that must not fail for technical reasons.
func hold(t *testing.T, s *Store, c Call) Result {
	t.Helper()
	r, err := s.Hold(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func correct(t *testing.T, s *Store, c Call, cost int64) {
	t.Helper()
	if err := s.Correct(t.Context(), c, cost); err != nil {
		t.Fatal(err)
	}
}

// callOf returns the n-th call of task runA of key 1.
func callOf(n int, amount, cap int64) Call {
	return Call{ID: fmt.Sprintf("req-%d", n), KeyID: 1, Run: runA, Amount: amount, Limits: Limits{Run: cap}, At: time.Now()}
}

// The reason for holding money first. 50 calls of one task start together. Each may cost up to 100, really costs 60 and
// takes a moment, like a call to a model. The cap is 500.
//
// Check-then-add, the way the daily and monthly budgets used to work, reads the total before the call and adds the cost
// after it. All calls read the same old total, so all of them pass.
func TestParallelCallsAgainstTheCap(t *testing.T) {
	const calls, worstCase, cost, limit = 50, 100, 60, 500
	s, rdb, _ := newStore(t, time.Hour, time.Minute)
	callModel := func() { time.Sleep(time.Duration(50+rand.IntN(20)) * time.Millisecond) }

	run := func(call func(n int)) {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for n := range calls {
			wg.Go(func() { <-start; call(n) })
		}
		close(start)
		wg.Wait()
	}

	t.Run("check-then-add", func(t *testing.T) {
		run(func(int) {
			if spent, _ := rdb.Get(t.Context(), "old").Int64(); spent >= limit {
				return
			}
			callModel()
			rdb.IncrBy(t.Context(), "old", cost)
		})
		spent, _ := rdb.Get(t.Context(), "old").Int64()
		t.Logf("spent %d with a cap of %d: %d over", spent, limit, spent-limit)
		if spent <= limit {
			t.Errorf("expected check-then-add to go over the cap, spent %d of %d", spent, limit)
		}
	})

	t.Run("hold-then-correct", func(t *testing.T) {
		run(func(n int) {
			c := callOf(n, worstCase, limit)
			for {
				r, err := s.Hold(t.Context(), c)
				if err != nil {
					t.Error(err)
					return
				}
				if r.Refused != "" && r.Busy {
					time.Sleep(5 * time.Millisecond) // what a client does after "Retry-After"
					continue
				}
				if r.Refused != "" {
					return
				}
				break
			}
			callModel()
			if err := s.Correct(t.Context(), c, cost); err != nil {
				t.Error(err)
			}
		})
		spent, _ := rdb.HGet(t.Context(), "run:1:"+runA, "spent").Int64()
		t.Logf("spent %d with a cap of %d: %d over", spent, limit, max(spent-limit, 0))
		if spent > limit {
			t.Errorf("went over the cap: spent %d of %d", spent, limit)
		}
		if spent <= limit-worstCase {
			t.Errorf("spent only %d of %d: a call that still fits was refused for good", spent, limit)
		}
	})
}

// A refusal is only final if more waiting cannot help.
func TestBusyOrExceeded(t *testing.T) {
	s, _, _ := newStore(t, time.Hour, time.Minute)
	first := callOf(1, 300, 500)
	if r := hold(t, s, first); r.Refused != "" {
		t.Fatalf("first call: %+v", r)
	}
	// 300 are held, not spent. If the first call turns out cheaper, the second one fits.
	second := callOf(2, 300, 500)
	if r := hold(t, s, second); r.Refused != ScopeRun || !r.Busy || r.FirstStop {
		t.Fatalf("want busy, got %+v", r)
	}
	// More than the whole cap never fits, whatever is running.
	if r := hold(t, s, callOf(3, 501, 500)); r.Refused != ScopeRun || r.Busy || !r.FirstStop {
		t.Fatalf("a call above the whole cap: %+v", r)
	}
	correct(t, s, first, 200)
	if r := hold(t, s, second); r.Refused != "" { // 200 + 300 = 500
		t.Fatalf("second call after the correction: %+v", r)
	}
	correct(t, s, second, 300)
	if r := hold(t, s, callOf(4, 1, 500)); r.Refused != ScopeRun || r.Busy || r.Spent != 500 || r.FirstStop {
		t.Fatalf("cap used up: %+v", r)
	}
	// A higher cap helps at once, and hitting that one is news again.
	if r := hold(t, s, callOf(5, 1, 600)); r.Refused != "" {
		t.Fatalf("after raising the cap: %+v", r)
	}
	if r := hold(t, s, callOf(6, 101, 600)); r.Refused != ScopeRun || !r.FirstStop {
		t.Fatalf("the higher cap: %+v", r)
	}
	// Another key with the same hash is another task.
	other := callOf(7, 500, 500)
	other.KeyID = 2
	if r := hold(t, s, other); r.Refused != "" {
		t.Fatalf("other key: %+v", r)
	}
}

// If a gateway crashes between hold and correction, the money is blocked until the hold expires and then free again.
func TestHoldOfACrashedCallExpires(t *testing.T) {
	const ttl = 500 * time.Millisecond
	s, _, _ := newStore(t, time.Hour, ttl)
	c := callOf(1, 400, 500)
	c.Limits.Daily = 500
	start := time.Now()
	hold(t, s, c)
	next := callOf(2, 400, 500)
	next.Limits.Daily = 500
	for {
		r := hold(t, s, next)
		if r.Refused == "" {
			break
		}
		if !r.Busy {
			t.Fatalf("the hold must not count as spent: %+v", r)
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("the hold never expired")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if d := time.Since(start); d < ttl {
		t.Fatalf("the hold was gone after %v, before its %v", d, ttl)
	}
	correct(t, s, next, 100)
	// The crashed call was only slow after all: its cost counts, and its hold is not given back a second time.
	correct(t, s, c, 100)
	last := callOf(3, 300, 500)
	last.Limits.Daily = 500
	if r := hold(t, s, last); r.Refused != "" { // 200 + 300 = 500
		t.Fatalf("300 must still fit: %+v", r)
	}
	if r := hold(t, s, callOf(4, 1, 500)); r.Refused == "" {
		t.Fatal("no room is left, but a call went through")
	}
}

// After the idle time the same start is a new task. A task with a running call is never idle, and refused calls are
// activity too: an agent that keeps trying must not get a fresh cap.
func TestIdleTimeStartsANewTask(t *testing.T) {
	const idle = 400 * time.Millisecond
	s, _, _ := newStore(t, idle, time.Minute)
	c := callOf(1, 500, 500)
	first := hold(t, s, c)
	time.Sleep(idle + 100*time.Millisecond)
	if r := hold(t, s, callOf(2, 1, 500)); r.Refused == "" || r.RunID != first.RunID {
		t.Fatalf("the first call still runs, got %+v", r)
	}
	correct(t, s, c, 500)
	for range 8 { // twice the idle time in total
		time.Sleep(idle / 4)
		if r := hold(t, s, callOf(3, 1, 500)); r.Refused != ScopeRun || r.Busy {
			t.Fatalf("a task that keeps trying must stay refused: %+v", r)
		}
	}
	time.Sleep(idle + 100*time.Millisecond)
	if r := hold(t, s, callOf(4, 500, 500)); r.Refused != "" || r.RunID == first.RunID {
		t.Fatalf("after the idle time: %+v (first task %s)", r, first.RunID)
	}
}

// Redis does not save to disk. After a restart the total of a task comes from MySQL, unless the task is over.
func TestTaskSurvivesARedisRestart(t *testing.T) {
	s, rdb, d := newStore(t, time.Hour, time.Minute)
	c := callOf(1, 400, 500)
	id := hold(t, s, c).RunID
	correct(t, s, c, 400)
	event := func(requestID, runID string, cost int64, at time.Time) {
		t.Helper()
		if _, err := d.Exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, cost_micros, status, run_id, created_at)
			VALUES (?, 1, 1, 1, 'm', ?, 200, ?, ?)`, requestID, cost, runID, at.UTC()); err != nil {
			t.Fatal(err)
		}
	}
	event("old", runA+"-1000000000000", 9999, time.Now().Add(-3*time.Hour)) // an earlier task with the same start
	event("req-1", id, 400, time.Now())

	rdb.FlushAll(t.Context())
	if r := hold(t, s, callOf(2, 200, 500)); r.Refused != ScopeRun || r.Busy || r.Spent != 400 || r.RunID != id {
		t.Fatalf("the restart gave the task a fresh cap: %+v", r)
	}
	if r := hold(t, s, callOf(3, 100, 500)); r.Refused != "" || r.RunID != id {
		t.Fatalf("100 are left: %+v", r)
	}

	rdb.FlushAll(t.Context())
	d.Exec("UPDATE usage_events SET created_at = ?", time.Now().UTC().Add(-2*time.Hour))
	if r := hold(t, s, callOf(4, 500, 500)); r.Refused != "" || r.RunID == id {
		t.Fatalf("that task is over, this is a new one: %+v", r)
	}
}

// Redis restarts while a call of a task runs. The agent sends its next call at once, before the usage event of the first
// one is written, so MySQL alone would not know its cost.
func TestCallRunningDuringARedisRestartCounts(t *testing.T) {
	s, rdb, d := newStore(t, time.Hour, time.Minute)
	first := callOf(1, 100, 500)
	id := hold(t, s, first).RunID
	first.RunID = id
	correct(t, s, first, 100)
	if _, err := d.Exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, cost_micros, status, run_id, created_at)
		VALUES ('req-1', 1, 1, 1, 'm', 100, 200, ?, ?)`, id, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	// Two calls run during the restart. Both must count, and the first one's cost only once.
	second, third := callOf(2, 150, 500), callOf(3, 150, 500)
	second.RunID, third.RunID = hold(t, s, second).RunID, hold(t, s, third).RunID
	rdb.FlushAll(t.Context())
	correct(t, s, second, 150)
	correct(t, s, third, 150)
	if r := hold(t, s, callOf(4, 101, 500)); r.Refused != ScopeRun || r.Busy || r.Spent != 400 || r.RunID != id {
		t.Fatalf("want 400 spent by task %s, got %+v", id, r)
	}
}

func TestDailyAndMonthlyBudget(t *testing.T) {
	s, _, _ := newStore(t, time.Hour, time.Minute)
	day1 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	n := 0
	// spend makes a call that costs its worst case, and returns the limit that refused it.
	spend := func(keyID, amount int64, l Limits, at time.Time) Scope {
		t.Helper()
		n++
		c := Call{ID: fmt.Sprint(n), KeyID: keyID, Amount: amount, Limits: l, At: at}
		r := hold(t, s, c)
		if r.Refused == "" {
			correct(t, s, c, amount)
		}
		return r.Refused
	}
	both := Limits{Daily: 100, Monthly: 250}
	if got := spend(1, 60, both, day1); got != "" {
		t.Fatalf("fresh key: %q", got)
	}
	if got := spend(1, 60, both, day1); got != ScopeDaily { // 120 > 100
		t.Fatalf("want daily, got %q", got)
	}
	if got := spend(1, 40, both, day1); got != "" { // exactly 100
		t.Fatalf("40 still fit: %q", got)
	}
	if got := spend(1, 0, both, day1); got != ScopeDaily { // a free call is refused too once the budget is used up
		t.Fatalf("used up: %q", got)
	}
	// The next day starts at zero, the month goes on.
	day2 := day1.Add(24 * time.Hour)
	if got := spend(1, 100, both, day2); got != "" {
		t.Fatalf("new day: %q", got)
	}
	if got := spend(1, 60, Limits{Daily: 1000, Monthly: 250}, day2); got != ScopeMonthly { // 200 + 60
		t.Fatalf("want monthly, got %q", got)
	}
	// Other keys are unaffected, and without a limit nothing is refused.
	if got := spend(2, 100, both, day1); got != "" {
		t.Fatalf("other key: %q", got)
	}
	if got := spend(3, 9999, Limits{}, day1); got != "" {
		t.Fatalf("no limits: %q", got)
	}
}

// Redis does not save to disk. After a restart, or if the key had no limit before, the totals of the day and the month
// come from MySQL: older hours from usage_hourly, the last hours from usage_events.
func TestBudgetsSurviveARedisRestart(t *testing.T) {
	s, rdb, d := newStore(t, time.Hour, time.Minute)
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := d.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	event := func(id string, keyID, cost int64, at time.Time) {
		t.Helper()
		exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, cost_micros, status, created_at)
			VALUES (?, ?, 1, 1, 'm', ?, 200, ?)`, id, keyID, cost, at)
	}
	event("now", 1, 40, now)
	event("other key", 2, 1000, now)
	event("last month", 1, 1000, monthStart.Add(-time.Second))
	exec("INSERT INTO usage_hourly (hour, key_id, model_alias, provider_id, cost_micros) VALUES (?, 1, 'm', 1, 1000)", monthStart.Add(-time.Hour))
	// The totals also have a row for the last hours. It must not count twice.
	exec("INSERT INTO usage_hourly (hour, key_id, model_alias, provider_id, cost_micros) VALUES (?, 1, 'm', 1, 40)", now.Truncate(time.Hour))
	month := int64(40)
	if old := now.Add(-3 * time.Hour).Truncate(time.Hour); !old.Before(monthStart) { // not in the first hours of a month
		exec("INSERT INTO usage_hourly (hour, key_id, model_alias, provider_id, cost_micros) VALUES (?, 1, 'm', 1, 25)", monthStart)
		month += 25
	}

	refused := func(n int, l Limits) Result {
		t.Helper()
		r := hold(t, s, Call{ID: fmt.Sprint(n), KeyID: 1, Amount: 10, Limits: l, At: now})
		return r
	}
	if r := refused(1, Limits{Monthly: month + 9}); r.Refused != ScopeMonthly || r.Busy || r.Spent != month {
		t.Fatalf("month: %+v, want %d spent", r, month)
	}
	running := Call{ID: "2", KeyID: 1, Amount: 10, Limits: Limits{Monthly: month + 10}, At: now}
	if r := hold(t, s, running); r.Refused != "" {
		t.Fatalf("this call fits exactly: %+v", r)
	}

	// Redis restarts while that call runs. When it ends, the counter must not start again at its cost alone.
	rdb.FlushAll(t.Context())
	correct(t, s, running, 10)
	month += 10 // its usage event is not written yet
	if r := refused(3, Limits{Monthly: month}); r.Refused != ScopeMonthly || r.Spent != month {
		t.Fatalf("after the restart: %+v, want %d spent", r, month)
	}
	event("running", 1, 10, time.Now())
	if now.Hour() >= 3 { // so that the hourly row of the month is not a part of today, unless today is the first
		today := int64(50)
		if now.Day() == 1 {
			today += 25
		}
		if r := refused(4, Limits{Daily: today}); r.Refused != ScopeDaily || r.Spent != today {
			t.Fatalf("day: %+v, want %d spent", r, today)
		}
	}
}

// If MySQL does not answer either, nothing may be written: a counter that starts at 0 would stay wrong for the whole day.
func TestUnknownTotalIsNotGuessed(t *testing.T) {
	s, rdb, d := newStore(t, time.Hour, time.Minute)
	d.Close()
	for _, l := range []Limits{{Run: 500}, {Daily: 500}, {Monthly: 500}} {
		c := callOf(1, 100, 0)
		c.Limits = l
		if _, err := s.Hold(t.Context(), c); err == nil {
			t.Errorf("%+v: want an error", l)
		}
		c.RunID = c.Run + "-1"
		if err := s.Correct(t.Context(), c, 100); err == nil {
			t.Errorf("%+v: want an error for the correction too", l)
		}
	}
	if keys, _ := rdb.Keys(t.Context(), "*").Result(); len(keys) != 0 {
		t.Errorf("written: %v", keys)
	}
}

// A refusal under one limit must not leave a hold under another.
func TestRefusedCallHoldsNothing(t *testing.T) {
	s, rdb, _ := newStore(t, time.Hour, time.Minute)
	c := callOf(1, 300, 1000)
	c.Limits.Daily, c.Limits.Monthly = 1000, 200
	if r := hold(t, s, c); r.Refused != ScopeMonthly {
		t.Fatalf("want monthly, got %+v", r)
	}
	if keys, _ := rdb.Keys(t.Context(), "*:holds").Result(); len(keys) != 0 {
		t.Fatalf("left behind: %v", keys)
	}
}

func TestRedisDownIsAnError(t *testing.T) {
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 100 * time.Millisecond})
	defer dead.Close()
	if _, err := New(dead, nil, time.Hour, time.Minute).Hold(context.Background(), callOf(1, 1, 500)); err == nil {
		t.Fatal("want an error, so the caller can decide")
	}
}
