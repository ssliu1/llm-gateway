package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/budget"
	"github.com/ssliu1/llm-gateway/internal/mockprovider"
	"github.com/ssliu1/llm-gateway/internal/usage"
)

// taskBody is the first call of an agent task: 10 output tokens at most, 2 micros each, plus its own size as input.
func taskBody(question, more string) string {
	return `{"model":"chat-default","max_tokens":10` + more + `,"messages":[{"role":"system","content":"You are an agent."},{"role":"user","content":"` + question + `"}]}`
}

func worstCase(body string) int64 { return int64(len(body)/4 + 10*2) }

// assertNothingHeld waits until no call holds money under a budget any more.
func assertNothingHeld(t *testing.T, e *env) {
	t.Helper()
	var held []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		held, _ = e.rdb.Keys(t.Context(), "*:holds").Result() // Redis deletes an empty set
		if len(held) == 0 {
			return
		}
	}
	t.Fatalf("money is still held: %v", held)
}

// runIDs waits for want usage rows and returns their task ids, oldest first.
func runIDs(t *testing.T, e *env, want int) (ids []string) {
	t.Helper()
	if n := usageCount("", want); n != want {
		t.Fatalf("%d usage rows, want %d", n, want)
	}
	rows, err := e.db.Query("SELECT run_id FROM usage_events ORDER BY created_at")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	return ids
}

func errorOf(t *testing.T, resp *http.Response) (code, message string) {
	t.Helper()
	var b struct {
		Error struct{ Code, Message string }
	}
	raw := readAll(t, resp)
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		t.Fatalf("not an error body: %s", raw)
	}
	return b.Error.Code, b.Error.Message
}

// Many calls of one task at once, against a cap with room for three worst cases. Whatever gets through, the money
// charged stays under the cap.
func TestParallelCallsOfOneTaskStayUnderTheCap(t *testing.T) {
	body := taskBody("Compare these papers.", "")
	cap := 3 * worstCase(body)
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000, runBudget: cap})
	e.mocks[0].SetFaults(mockprovider.Faults{FirstTokenDelayMs: 50})

	var mu sync.Mutex
	codes := map[string]int{}
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			resp := do("/v1/chat/completions", body, nil)
			code := "ok"
			if resp.StatusCode != 200 {
				code, _ = errorOf(t, resp)
				final := code == "run_budget_exceeded"
				if resp.StatusCode != 429 || (resp.Header.Get("X-Should-Retry") == "false") != final || (resp.Header.Get("Retry-After") == "1") == final {
					t.Errorf("%s: status %d, headers %v", code, resp.StatusCode, resp.Header)
				}
			}
			mu.Lock()
			codes[code]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if codes["ok"] < 3 || codes["ok"]+codes["run_budget_busy"]+codes["run_budget_exceeded"] != 40 {
		t.Fatalf("answers: %v", codes)
	}
	assertNothingHeld(t, e)
	usageCount("", codes["ok"])
	var spent, charged int64
	e.db.QueryRow("SELECT SUM(cost_micros) FROM usage_events").Scan(&spent)
	e.db.QueryRow("SELECT SUM(amount_micros) FROM balance_txns WHERE type = 'settle'").Scan(&charged)
	if spent > cap || spent != charged || spent == 0 {
		t.Fatalf("spent %d, charged %d, cap %d (%v)", spent, charged, cap, codes)
	}
}

// A conversation as an agent sends it: every call repeats everything before it, and the system prompt holds the time.
func TestAgentConversationIsOneTask(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
	type message map[string]any
	ask := func(question string, steps int, hdr map[string]string) {
		t.Helper()
		history := []message{{"role": "user", "content": question}}
		for i := range steps {
			body, _ := json.Marshal(map[string]any{"model": "chat-default", "max_tokens": 10, "stream": i%2 == 1,
				"messages": append([]message{{"role": "system", "content": fmt.Sprintf("Time: 10:15:%02d", i)}}, history...)})
			if resp := do("/v1/chat/completions", string(body), hdr); resp.StatusCode != 200 {
				t.Fatalf("status %d: %s", resp.StatusCode, readAll(t, resp))
			} else {
				readAll(t, resp)
			}
			call := fmt.Sprintf("call-%d", i)
			history = append(history,
				message{"role": "assistant", "content": nil, "tool_calls": []any{message{"id": call, "type": "function", "function": message{"name": "search", "arguments": "{}"}}}},
				message{"role": "tool", "tool_call_id": call, "content": "a result"})
		}
		assertNothingHeld(t, e)
	}
	ask("Compare these papers.", 4, nil)
	ask("Another question.", 1, nil)
	ask("Planner prompt", 1, map[string]string{"X-Run-Id": "job-7"})
	ask("Writer prompt", 1, map[string]string{"X-Run-Id": "job-7"})
	ids := runIDs(t, e, 7)
	if ids[0] == "" || ids[1] != ids[0] || ids[2] != ids[0] || ids[3] != ids[0] {
		t.Errorf("one conversation was split: %v", ids[:4])
	}
	if ids[4] == "" || ids[4] == ids[0] {
		t.Errorf("another question must be another task: %v", ids)
	}
	if ids[5] == "" || ids[5] != ids[6] || ids[5] == ids[4] {
		t.Errorf("X-Run-Id must join the two agents: %v", ids)
	}
	// Embeddings have no messages. They belong to a task only if the app says so.
	readAll(t, do("/v1/embeddings", embedBody, nil))
	if n := usageCount("WHERE run_id = ''", 1); n != 1 {
		t.Errorf("%d rows without a task, want 1", n)
	}
}

// A call whose worst case is above the whole cap is refused for good, with a hint, even while other calls are running.
func TestCallAboveTheWholeCap(t *testing.T) {
	small := taskBody("hi", "")
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000, runBudget: worstCase(small)})
	running, release := make(chan struct{}), make(chan struct{})
	e.useUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		close(running)
		<-release
		replyJSON(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)(w, r)
	})
	done := make(chan int)
	go func() { done <- do("/v1/chat/completions", small, nil).StatusCode }()
	<-running

	if code, msg := errorOf(t, do("/v1/chat/completions", small, nil)); code != "run_budget_busy" {
		t.Errorf("a call that will fit later: %s %s", code, msg)
	}
	resp := do("/v1/chat/completions", strings.Replace(small, `"max_tokens":10`, `"max_tokens":11`, 1), nil)
	code, msg := errorOf(t, resp)
	if code != "run_budget_exceeded" || resp.Header.Get("X-Should-Retry") != "false" ||
		!strings.Contains(msg, "raise the cap") || !strings.Contains(msg, "smaller max_tokens") {
		t.Errorf("a call that never fits: %s %s", code, msg)
	}
	close(release)
	if status := <-done; status != 200 {
		t.Errorf("the running call: %d", status)
	}
	var stops int
	e.db.QueryRow("SELECT COUNT(*) FROM run_stops WHERE key_id = 1 AND cap_micros = ?", worstCase(small)).Scan(&stops)
	if stops != 1 {
		t.Errorf("%d rows in run_stops, want 1", stops)
	}
}

// However a call ends, its hold becomes what was charged, once.
func TestHoldIsCorrectedHoweverTheCallEnds(t *testing.T) {
	stream := taskBody("hi", `,"stream":true`)
	cases := []struct {
		name  string
		setup setup
		run   func(t *testing.T, e *env, do func(path, body string, hdr map[string]string) *http.Response)
		free  bool // nothing may be charged
	}{
		{name: "failover", setup: setup{providers: 2, balance: 10_000_000},
			run: func(t *testing.T, e *env, do func(string, string, map[string]string) *http.Response) {
				e.db.Exec(`INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros) VALUES (2, 'mock-chat', 1000000, 2000000)`)
				e.reloadConfig(t)
				e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
				if resp := do("/v1/chat/completions", taskBody("hi", ""), nil); resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock-1" {
					t.Fatalf("status %d from %q", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"))
				}
			}},
		{name: "all providers down", setup: setup{balance: 10_000_000}, free: true,
			run: func(t *testing.T, e *env, do func(string, string, map[string]string) *http.Response) {
				e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
				if resp := do("/v1/chat/completions", taskBody("hi", ""), nil); resp.StatusCode < 500 {
					t.Fatalf("status %d", resp.StatusCode)
				}
			}},
		{name: "broken stream", setup: setup{balance: 10_000_000},
			run: func(t *testing.T, e *env, do func(string, string, map[string]string) *http.Response) {
				e.mocks[0].SetFaults(mockprovider.Faults{BreakStreamAfter: 3})
				if body := readAll(t, do("/v1/chat/completions", stream, nil)); !strings.Contains(body, "upstream_error") {
					t.Fatalf("the stream did not break: %s", body)
				}
			}},
		{name: "client gone", setup: setup{balance: 10_000_000},
			run: func(t *testing.T, e *env, _ func(string, string, map[string]string) *http.Response) {
				e.mocks[0].SetFaults(mockprovider.Faults{TokensPerSec: 20})
				cancelAfterFirstLine(t, e, stream)
			}},
		{name: "no balance", setup: setup{balance: 1}, free: true,
			run: func(t *testing.T, e *env, do func(string, string, map[string]string) *http.Response) {
				if resp := do("/v1/chat/completions", taskBody("hi", ""), nil); resp.StatusCode != 402 {
					t.Fatalf("status %d", resp.StatusCode)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.setup.billing, c.setup.runBudget, c.setup.dailyBudget = true, 100_000, 100_000
			e, do := newEnv(t, c.setup)
			c.run(t, e, do)
			assertNothingHeld(t, e)

			var charged int64
			e.db.QueryRow("SELECT COALESCE(SUM(amount_micros), 0) FROM balance_txns WHERE type = 'settle'").Scan(&charged)
			if (charged == 0) != c.free {
				t.Errorf("charged %d", charged)
			}
			tasks, _ := e.rdb.Keys(t.Context(), "run:1:*").Result()
			counted := int64(-1)
			for _, key := range tasks {
				if !strings.HasSuffix(key, ":held") {
					counted, _ = e.rdb.HGet(t.Context(), key, "spent").Int64()
				}
			}
			day, _ := e.rdb.Get(t.Context(), "budget:1:d:"+time.Now().UTC().Format("20060102")).Int64()
			if counted != charged || day != charged {
				t.Errorf("charged %d, but the task counts %d and the day %d", charged, counted, day)
			}
		})
	}
}

// A cached answer costs nothing, so a task gets it even when its cap is used up.
func TestCachedAnswerNeedsNoBudget(t *testing.T) {
	body := taskBody("hi", `,"temperature":0`)
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000, runBudget: worstCase(body)})
	readAll(t, do("/v1/chat/completions", body, nil))
	assertNothingHeld(t, e)
	resp := do("/v1/chat/completions", body, nil)
	if readAll(t, resp); resp.StatusCode != 200 || resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("repeat: status %d, X-Cache %q", resp.StatusCode, resp.Header.Get("X-Cache"))
	}
	if code, _ := errorOf(t, do("/v1/chat/completions", taskBody("hi", `,"temperature":1`), nil)); code != "run_budget_exceeded" {
		t.Fatalf("a call that is not cached: %s", code)
	}
}

// Without Redis there is no cap. The request goes through and is still charged.
func TestBudgetWithRedisDown(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000, runBudget: 1, dailyBudget: 1})
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 50 * time.Millisecond})
	t.Cleanup(func() { dead.Close() })
	e.h.Budget = budget.New(dead, e.db, time.Hour, time.Minute)
	if resp := do("/v1/chat/completions", taskBody("hi", ""), nil); resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, readAll(t, resp))
	} else {
		io.Copy(io.Discard, resp.Body)
	}
	if ids := runIDs(t, e, 1); ids[0] != "" {
		t.Errorf("task %q, want none", ids[0])
	}
	assertSettled(t, e)
}

// Redis restarts while a call runs. The agent sends the next call at once, before the usage row of the first is written.
func TestCallRunningDuringARedisRestartCounts(t *testing.T) {
	body := taskBody("hi", "")
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000, runBudget: worstCase(body) + 25})
	e.h.Usage = usage.NewWriter(e.db, 1000, 1000, time.Hour, nil) // not running, so no row is ever written
	e.useUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		e.rdb.FlushAll(r.Context())
		replyJSON(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":10}}`)(w, r) // costs 30
	})
	if resp := do("/v1/chat/completions", body, nil); resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, readAll(t, resp))
	} else {
		readAll(t, resp)
	}
	assertNothingHeld(t, e)
	if code, msg := errorOf(t, do("/v1/chat/completions", body, nil)); code != "run_budget_exceeded" {
		t.Fatalf("the cost of the running call was lost: %s %s", code, msg)
	}
}

// The same for the daily budget.
func TestDailyBudgetSurvivesARedisRestart(t *testing.T) {
	body := taskBody("hi", "")
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000, dailyBudget: worstCase(body) + 1})
	readAll(t, do("/v1/chat/completions", body, nil))
	runIDs(t, e, 1) // waits for the usage row
	e.rdb.FlushAll(t.Context())
	if code, _ := errorOf(t, do("/v1/chat/completions", body, nil)); code != "budget_daily_exceeded" {
		t.Fatalf("the restart gave the key a fresh budget: %s", code)
	}
}

// Redis keeps nothing on disk. After a restart the task goes on with the total from MySQL.
func TestCapSurvivesARedisRestart(t *testing.T) {
	body := taskBody("hi", "")
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000, runBudget: worstCase(body) + 1})
	readAll(t, do("/v1/chat/completions", body, nil))
	first := runIDs(t, e, 1)[0]
	e.rdb.FlushAll(t.Context())
	resp := do("/v1/chat/completions", body, nil)
	if code, msg := errorOf(t, resp); code != "run_budget_exceeded" {
		t.Fatalf("the restart gave the task a fresh cap: %d %s %s", resp.StatusCode, code, msg)
	}
	var stopped string
	e.db.QueryRow("SELECT run_id FROM run_stops").Scan(&stopped)
	if stopped != first {
		t.Errorf("stopped task %q, want %q", stopped, first)
	}
}
