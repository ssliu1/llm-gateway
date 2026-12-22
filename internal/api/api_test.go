package api_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/api"
	"github.com/ssliu1/llm-gateway/internal/auth"
	"github.com/ssliu1/llm-gateway/internal/billing"
	"github.com/ssliu1/llm-gateway/internal/budget"
	"github.com/ssliu1/llm-gateway/internal/cache"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/idempotency"
	"github.com/ssliu1/llm-gateway/internal/livefeed"
	"github.com/ssliu1/llm-gateway/internal/mockprovider"
	"github.com/ssliu1/llm-gateway/internal/observability"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/ratelimit"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/testutil"
	"github.com/ssliu1/llm-gateway/internal/usage"
)

const testKey = "sk-gw-integration-test"

// env is a complete environment: real Redis/MySQL + several mock providers + the gateway.
type env struct {
	gw    *httptest.Server
	mocks []*mockprovider.Server
	h     *api.Handler
	db    *sql.DB
	bill  *billing.Service
	rdb   *redis.Client
}

type setup struct {
	providers int
	rpm       int
	allowlist string
	idem      bool
	// idemDown points the idempotency store at a Redis that does not answer, as in a Redis outage. The rest of the
	// gateway keeps the working Redis, so only the idempotency check fails.
	idemDown bool
	header   time.Duration

	maxConc      int  // per-key concurrency limit
	reload       bool // run the config hot-reloader
	health       bool // run the active health checker (50ms interval)
	samePriority bool // all providers in one priority group (load is spread by weight)
	billing      bool // enable billing, budget and cache with mock prices
	// balanceMode is how billing reserves balance: "redis" (default, as in production), "redis-down" (Redis
	// reservations configured but Redis does not answer, so every reservation falls back to MySQL) or "mysql".
	balanceMode string
	balance     int64 // initial org balance in micro-units
	dailyBudget int64
	runBudget   int64 // spending cap per agent task
	// semantic > 0 turns the semantic cache on with this threshold (needs billing, which turns the cache on).
	// Questions are embedded by the alias embed-lexical, routed to provider semanticProvider (1-based, default 1).
	semantic         float64
	semanticProvider int
	// opt, if set, adjusts the handler options (for example to shrink the stream limits).
	opt func(*api.Options)
}

func newEnv(t *testing.T, s setup) (*env, func(path, body string, hdr map[string]string) *http.Response) {
	t.Helper()
	if s.providers == 0 {
		s.providers = 1
	}
	if s.header == 0 {
		s.header = 5 * time.Second
	}
	d := testutil.NewMySQL(t)
	rdb := testutil.NewRedis(t)

	e := &env{db: d}
	d.Exec("INSERT INTO orgs (name) VALUES ('o')")
	d.Exec("INSERT INTO projects (org_id, name) VALUES (1, 'p')")
	var allow any
	if s.allowlist != "" {
		allow = s.allowlist
	}
	if _, err := d.Exec(`INSERT INTO api_keys (project_id, key_hash, prefix, rpm, max_concurrency, run_budget_micros, daily_budget_micros, model_allowlist)
		VALUES (1, ?, 'sk-gw-inte', ?, ?, ?, ?, ?)`,
		auth.Hash(testKey), s.rpm, s.maxConc, s.runBudget, s.dailyBudget, allow); err != nil {
		t.Fatal(err)
	}
	d.Exec("INSERT INTO models (alias) VALUES ('chat-default')")
	for i := 0; i < s.providers; i++ {
		m := mockprovider.New()
		ms := httptest.NewServer(m.Handler())
		t.Cleanup(ms.Close)
		e.mocks = append(e.mocks, m)
		d.Exec("INSERT INTO providers (name, kind, base_url) VALUES (?, 'mock', ?)", fmt.Sprintf("mock-%d", i), ms.URL)
		priority := i
		if s.samePriority {
			priority = 0
		}
		d.Exec("INSERT INTO model_routes (model_id, provider_id, upstream_model, priority) VALUES (1, ?, 'mock-chat', ?)", i+1, priority)
	}
	if s.billing {
		// two more aliases routed to provider 1, and prices for everything it serves
		d.Exec("INSERT INTO models (alias) VALUES ('embed-default'), ('rerank-default')")
		d.Exec("INSERT INTO model_routes (model_id, provider_id, upstream_model, priority) VALUES (2, 1, 'mock-embed', 0), (3, 1, 'mock-rerank', 0)")
		d.Exec(`INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros) VALUES
			(1, 'mock-chat', 1000000, 2000000), (1, 'mock-embed', 100000, 0), (1, 'mock-rerank', 100000, 0)`)
		switch s.balanceMode {
		case "mysql":
			e.bill = billing.New(d)
		case "redis-down":
			dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 100 * time.Millisecond})
			t.Cleanup(func() { dead.Close() })
			e.bill = billing.NewWithRedis(d, dead)
		default:
			e.bill = billing.NewWithRedis(d, rdb)
		}
		if s.balance > 0 {
			if err := e.bill.TopUp(context.Background(), 1, s.balance, "init"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if s.semantic > 0 {
		if s.semanticProvider == 0 {
			s.semanticProvider = 1
		}
		d.Exec("INSERT INTO models (alias) VALUES ('embed-lexical')")
		d.Exec(`INSERT INTO model_routes (model_id, provider_id, upstream_model, priority)
			SELECT id, ?, 'mock-embed-lexical', 0 FROM models WHERE alias = 'embed-lexical'`, s.semanticProvider)
	}
	snap, err := config.Load(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	uw := usage.NewWriter(d, 1000, 10, 20*time.Millisecond, nil)
	ctx, cancel := context.WithCancel(context.Background())
	uw.Start(ctx)
	t.Cleanup(func() { cancel(); uw.Wait() })

	opt := api.DefaultOptions()
	opt.RetryBase, opt.RetryMax = time.Millisecond, 5*time.Millisecond
	opt.SemanticEmbedModel = "embed-lexical"
	if s.opt != nil {
		s.opt(&opt)
	}
	h := &api.Handler{
		Cfg: config.NewHolder(snap), Limiter: ratelimit.New(rdb), Usage: uw, Live: livefeed.New(100),
		Metrics: observability.NewMetrics(), Breakers: resilience.NewRegistry(resilience.DefaultBreakerConfig()),
		HTTP: providers.NewHTTPClient(s.header), Opt: opt,
	}
	if s.maxConc > 0 {
		h.Sem = ratelimit.NewSemaphore(rdb, time.Minute)
	}
	if s.idem {
		h.Idem = idempotency.New(rdb)
	}
	if s.idemDown {
		dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 100 * time.Millisecond})
		t.Cleanup(func() { dead.Close() })
		h.Idem = idempotency.New(dead)
	}
	if s.billing {
		h.Billing, h.Budget, h.Cache = e.bill, budget.New(rdb, d, time.Hour, opt.StaleAfter()), cache.New(rdb, time.Minute)
		if s.semantic > 0 {
			h.Semantic = cache.NewSemantic(rdb, time.Minute, s.semantic)
		}
	}
	h.Metrics.ExportBreakerStates(h.BreakerStates)
	e.h = h
	e.rdb = rdb
	if s.health {
		hctx, hcancel := context.WithCancel(context.Background())
		t.Cleanup(hcancel)
		go (&resilience.Checker{Holder: h.Cfg, Breakers: h.Breakers, Client: h.HTTP, Interval: 50 * time.Millisecond, Timeout: time.Second}).Run(hctx)
	}
	if s.reload {
		rctx, rcancel := context.WithCancel(context.Background())
		t.Cleanup(rcancel)
		go (&config.Reloader{DB: d, Holder: h.Cfg, RDB: rdb, PollEvery: time.Hour}).Run(rctx)
		time.Sleep(200 * time.Millisecond)
	}
	e.gw = httptest.NewServer(h.Routes())
	t.Cleanup(e.gw.Close)

	usageCount = func(where string, want int) int {
		t.Helper()
		count := func() (n int) {
			if err := d.QueryRow("SELECT COUNT(*) FROM usage_events " + where).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		for deadline := time.Now().Add(10 * time.Second); count() < want && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond) // a row too many would arrive late as well
		return count()
	}
	do := func(path, body string, hdr map[string]string) *http.Response {
		req, _ := http.NewRequest("POST", e.gw.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	return e, do
}

// usageCount returns the number of usage rows that match where. Rows are written in the background after the response
// was sent, so it waits until there are want of them (up to 10 s), and then a little longer before the final count, so
// that a test which expects no row, or no extra one, does not pass just because it looked too early.
var usageCount func(where string, want int) int

const chatBody = `{"model":"chat-default","messages":[{"role":"user","content":"hello"}],"max_tokens":5}`
const streamBody = `{"model":"chat-default","stream":true,"messages":[{"role":"user","content":"hello"}],"max_tokens":5}`

func readAll(t *testing.T, r *http.Response) string {
	t.Helper()
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return string(b)
}

func TestChatNonStreamAndUsageRecorded(t *testing.T) {
	_, do := newEnv(t, setup{})
	resp := do("/v1/chat/completions", chatBody, nil)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, `"completion_tokens":5`) {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Request-Id") == "" || resp.Header.Get("X-Gateway-Provider") != "mock-0" {
		t.Fatalf("unexpected response headers: %v", resp.Header)
	}
	if n := usageCount("WHERE status=200 AND completion_tokens=5 AND provider_id=1", 1); n != 1 {
		t.Fatalf("expected 1 usage record, got %d", n)
	}
}

func TestChatStream(t *testing.T) {
	_, do := newEnv(t, setup{})
	resp := do("/v1/chat/completions", streamBody, nil)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type=%s", ct)
	}
	body := readAll(t, resp)
	if !strings.Contains(body, "data: [DONE]") || !strings.Contains(body, `"completion_tokens":5`) {
		t.Fatalf("body=%s", body)
	}
	if n := usageCount("WHERE status=200 AND completion_tokens=5", 1); n != 1 {
		t.Fatalf("expected 1 streaming usage record, got %d", n)
	}
}

func TestAuthAndAllowlist(t *testing.T) {
	_, do := newEnv(t, setup{allowlist: `["other-model"]`})
	resp := do("/v1/chat/completions", chatBody, map[string]string{"Authorization": "Bearer wrong"})
	if resp.StatusCode != 401 {
		t.Fatalf("wrong key should give 401, got %d", resp.StatusCode)
	}
	resp = do("/v1/chat/completions", chatBody, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("model outside the allowlist should give 403, got %d", resp.StatusCode)
	}
}

// A key that was refused gets the same status everywhere. GET /v1/models used to answer 401 for a disabled key.
func TestRefusedKeyGetsTheSameStatusEverywhere(t *testing.T) {
	e, _ := newEnv(t, setup{})
	if _, err := e.db.Exec("UPDATE api_keys SET disabled = 1"); err != nil {
		t.Fatal(err)
	}
	e.reloadConfig(t)
	for _, endpoint := range []string{"POST /v1/chat/completions", "POST /v1/embeddings", "POST /v1/rerank", "GET /v1/models"} {
		for header, want := range map[string]int{"Bearer " + testKey: 403, "Bearer wrong": 401, "": 401} {
			method, path, _ := strings.Cut(endpoint, " ")
			req, _ := http.NewRequest(method, e.gw.URL+path, strings.NewReader(chatBody))
			req.Header.Set("Authorization", header)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if body := readAll(t, resp); resp.StatusCode != want || !strings.Contains(body, "invalid_api_key") {
				t.Errorf("%s with %q: want %d invalid_api_key, got %d %s", endpoint, header, want, resp.StatusCode, body)
			}
		}
	}
}

func TestRateLimit429(t *testing.T) {
	_, do := newEnv(t, setup{rpm: 3})
	codes := map[int]int{}
	var last *http.Response
	for i := 0; i < 6; i++ {
		last = do("/v1/chat/completions", chatBody, nil)
		codes[last.StatusCode]++
		readAll(t, last)
	}
	if codes[200] != 3 || codes[429] != 3 {
		t.Fatalf("expected 3x 200 + 3x 429: %v", codes)
	}
	if last.Header.Get("Retry-After") == "" {
		t.Fatal("429 should carry Retry-After")
	}
}

// Primary provider down -> retry fails over to the backup; the client notices nothing.
func TestFailoverToBackup(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	resp := do("/v1/chat/completions", chatBody, nil)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock-1" {
		t.Fatalf("should fail over to mock-1: status=%d provider=%s body=%s", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), body)
	}
}

// After consecutive failures the breaker opens: the primary provider is no longer called.
func TestBreakerStopsCallingDownProvider(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	for i := 0; i < 30; i++ {
		readAll(t, do("/v1/chat/completions", chatBody, nil))
	}
	before := e.mocks[0].Requests()
	for i := 0; i < 10; i++ {
		if r := do("/v1/chat/completions", chatBody, nil); r.StatusCode != 200 {
			t.Fatalf("requests should still succeed while open (via the backup), got %d", r.StatusCode)
		}
	}
	if after := e.mocks[0].Requests(); after != before {
		t.Fatalf("primary provider must not be called after the breaker opened: before=%d after=%d", before, after)
	}
}

// Upstream hangs (no response headers) -> timeout -> fail over to the backup.
func TestHangTriggersTimeoutAndFailover(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2, header: 200 * time.Millisecond})
	e.mocks[0].SetFaults(mockprovider.Faults{Hang: true})
	resp := do("/v1/chat/completions", chatBody, nil)
	readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock-1" {
		t.Fatalf("status=%d provider=%s", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"))
	}
}

// All providers fail -> 502; 4xx is passed through unchanged and not retried.
func TestAllFailAnd4xxPassthrough(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	e.mocks[1].SetFaults(mockprovider.Faults{Down: true})
	if r := do("/v1/chat/completions", chatBody, nil); r.StatusCode != 502 {
		t.Fatalf("all failing should give 502, got %d", r.StatusCode)
	}
	e.mocks[0].SetFaults(mockprovider.Faults{ErrorRate: 1, ErrorStatus: 400})
	r0 := e.mocks[0].Requests()
	if r := do("/v1/chat/completions", chatBody, nil); r.StatusCode != 400 {
		t.Fatalf("upstream 400 should be passed through, got %d", r.StatusCode)
	}
	if e.mocks[0].Requests() != r0+1 {
		t.Fatal("4xx must not be retried")
	}
}

// Upstream drops after the first byte: no retry and no failover, the client gets an error event, upstream is called exactly once.
func TestNoRetryAfterFirstByte(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2})
	e.mocks[0].SetFaults(mockprovider.Faults{BreakStreamAfter: 2})
	resp := do("/v1/chat/completions", streamBody, nil)
	body := readAll(t, resp)
	if !strings.Contains(body, `"type":"upstream_error"`) {
		t.Fatalf("expected an error event: %s", body)
	}
	if e.mocks[0].Requests() != 1 || e.mocks[1].Requests() != 0 {
		t.Fatalf("no retry/failover after the first byte: a=%d b=%d", e.mocks[0].Requests(), e.mocks[1].Requests())
	}
}

// 10 concurrent requests with the same Idempotency-Key: upstream is called exactly once.
func TestIdempotencyConcurrent(t *testing.T) {
	e, do := newEnv(t, setup{idem: true})
	e.mocks[0].SetFaults(mockprovider.Faults{FirstTokenDelayMs: 300})
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := do("/v1/chat/completions", chatBody, map[string]string{"Idempotency-Key": "abc"})
			readAll(t, resp)
			mu.Lock()
			codes[resp.StatusCode]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if e.mocks[0].Requests() != 1 || codes[200] != 1 || codes[409] != 9 {
		t.Fatalf("upstream calls=%d codes=%v", e.mocks[0].Requests(), codes)
	}
	// Once finished, a later request is replayed directly and upstream is still called only once
	resp := do("/v1/chat/completions", chatBody, map[string]string{"Idempotency-Key": "abc"})
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("Idempotent-Replayed") != "true" || !strings.Contains(body, "completion_tokens") {
		t.Fatalf("expected replay: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	if e.mocks[0].Requests() != 1 {
		t.Fatal("a replay must not call upstream again")
	}
	// same key with different content -> 422
	resp = do("/v1/chat/completions", strings.Replace(chatBody, "hello", "bye", 1), map[string]string{"Idempotency-Key": "abc"})
	if resp.StatusCode != 422 {
		t.Fatalf("different content should give 422, got %d", resp.StatusCode)
	}
}

// Streaming responses can also be replayed idempotently.
func TestIdempotencyStreamReplay(t *testing.T) {
	e, do := newEnv(t, setup{idem: true})
	first := readAll(t, do("/v1/chat/completions", streamBody, map[string]string{"Idempotency-Key": "s1"}))
	resp := do("/v1/chat/completions", streamBody, map[string]string{"Idempotency-Key": "s1"})
	second := readAll(t, resp)
	if resp.Header.Get("Idempotent-Replayed") != "true" || second != first || e.mocks[0].Requests() != 1 {
		t.Fatalf("streaming replay mismatch replayed=%s calls=%d", resp.Header.Get("Idempotent-Replayed"), e.mocks[0].Requests())
	}
}

// Client disconnects midway -> the upstream request is cancelled too (no more pointless generation or cost).
func TestClientDisconnectCancelsUpstream(t *testing.T) {
	e, _ := newEnv(t, setup{})
	e.mocks[0].SetFaults(mockprovider.Faults{TokensPerSec: 5}) // slow output, about 3 seconds for the whole stream
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.gw.URL+"/v1/chat/completions", strings.NewReader(streamBody))
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Scan() // disconnect right after the first line
	if e.mocks[0].Active() != 1 {
		t.Fatalf("expected 1 in-flight upstream request before disconnect, got %d", e.mocks[0].Active())
	}
	cancel()
	resp.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for e.mocks[0].Active() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("upstream request was not cancelled after the client disconnected")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := usageCount("WHERE status=499", 1); n != 1 {
		t.Fatalf("expected exactly one status=499 record after disconnect, got %d", n)
	}
}

func TestModelsAndMetrics(t *testing.T) {
	e, _ := newEnv(t, setup{})
	req, _ := http.NewRequest("GET", e.gw.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, _ := http.DefaultClient.Do(req)
	var out struct {
		Data []struct{ ID string } `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if len(out.Data) != 1 || out.Data[0].ID != "chat-default" {
		t.Fatalf("%+v", out)
	}
	if len(e.metricLines(t, "go_goroutines ")) != 1 {
		t.Fatal("metrics output is empty")
	}
}

// reloadConfig rebuilds the config snapshot from MySQL (the hot-reload mechanism arrives in v0.3).
func (e *env) reloadConfig(t *testing.T) {
	t.Helper()
	snap, err := config.Load(context.Background(), e.db)
	if err != nil {
		t.Fatal(err)
	}
	e.h.Cfg.Store(snap)
}

// cancelAfterFirstLine sends a streaming request and disconnects right after the first line arrives.
func cancelAfterFirstLine(t *testing.T, e *env, body string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.gw.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Scan()
	cancel()
	resp.Body.Close()
}

// addAnthropicProvider adds a provider of kind anthropic (served by the mock's /v1/messages) and an alias that
// routes only to it, plus a price so the request is billed.
func (e *env) addAnthropicProvider(t *testing.T) *mockprovider.Server {
	t.Helper()
	m := mockprovider.New()
	ms := httptest.NewServer(m.Handler())
	t.Cleanup(ms.Close)
	e.db.Exec("INSERT INTO providers (name, kind, base_url) VALUES ('claude-mock', 'anthropic', ?)", ms.URL)
	var pid, mid int64
	e.db.QueryRow("SELECT id FROM providers WHERE name='claude-mock'").Scan(&pid)
	e.db.Exec("INSERT INTO models (alias) VALUES ('claude-default')")
	e.db.QueryRow("SELECT id FROM models WHERE alias='claude-default'").Scan(&mid)
	e.db.Exec("INSERT INTO model_routes (model_id, provider_id, upstream_model, priority) VALUES (?, ?, 'claude-mock-1', 0)", mid, pid)
	e.db.Exec("INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, output_per_mtok_micros) VALUES (?, 'claude-mock-1', 3000000, 15000000)", pid)
	e.reloadConfig(t)
	return m
}

// gw_api_requests_total is what the HPA scales on, so it must exist before the first request (a fresh pod reports 0
// instead of nothing) and count rejected requests too.
func TestAPIRequestCounterExistsFromStart(t *testing.T) {
	e, do := newEnv(t, setup{})
	metric := func() string { return strings.Join(e.metricLines(t, "gw_api_requests_total "), "\n") }
	if got := metric(); got != "gw_api_requests_total 0" {
		t.Fatalf("before any request: %q", got)
	}
	do("/v1/chat/completions", chatBody, map[string]string{"Authorization": "Bearer wrong"}).Body.Close()
	do("/v1/chat/completions", chatBody, nil).Body.Close()
	if got := metric(); got != "gw_api_requests_total 2" {
		t.Fatalf("after a 401 and a 200: %q", got)
	}
}
