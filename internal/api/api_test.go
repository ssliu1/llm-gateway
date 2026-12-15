package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/api"
	"github.com/ssliu1/llm-gateway/internal/auth"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/idempotency"
	"github.com/ssliu1/llm-gateway/internal/mockprovider"
	"github.com/ssliu1/llm-gateway/internal/observability"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/ratelimit"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/testutil"
	"github.com/ssliu1/llm-gateway/internal/usage"
)

const testKey = "sk-gw-integration-test"

// env 是一套完整环境：真实 Redis/MySQL + 若干 mock 供应商 + 网关。
type env struct {
	gw    *httptest.Server
	mocks []*mockprovider.Server
	h     *api.Handler
}

type setup struct {
	providers int
	rpm       int
	allowlist string
	idem      bool
	header    time.Duration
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

	e := &env{}
	d.Exec("INSERT INTO orgs (name) VALUES ('o')")
	d.Exec("INSERT INTO projects (org_id, name) VALUES (1, 'p')")
	var allow any
	if s.allowlist != "" {
		allow = s.allowlist
	}
	if _, err := d.Exec(`INSERT INTO api_keys (project_id, key_hash, prefix, rpm, model_allowlist) VALUES (1, ?, 'sk-gw-inte', ?, ?)`,
		auth.Hash(testKey), s.rpm, allow); err != nil {
		t.Fatal(err)
	}
	d.Exec("INSERT INTO models (alias) VALUES ('chat-default')")
	for i := 0; i < s.providers; i++ {
		m := mockprovider.New()
		ms := httptest.NewServer(m.Handler())
		t.Cleanup(ms.Close)
		e.mocks = append(e.mocks, m)
		d.Exec("INSERT INTO providers (name, kind, base_url) VALUES (?, 'mock', ?)", fmt.Sprintf("mock-%d", i), ms.URL)
		d.Exec("INSERT INTO model_routes (model_id, provider_id, upstream_model, priority) VALUES (1, ?, 'mock-chat', ?)", i+1, i)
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
	h := &api.Handler{
		Cfg: config.NewHolder(snap), Limiter: ratelimit.New(rdb), Usage: uw,
		Metrics: observability.NewMetrics(), Breakers: resilience.NewRegistry(resilience.DefaultBreakerConfig()),
		HTTP: providers.NewHTTPClient(s.header), Opt: opt,
	}
	if s.idem {
		h.Idem = idempotency.New(rdb)
	}
	e.h = h
	e.gw = httptest.NewServer(h.Routes())
	t.Cleanup(e.gw.Close)

	usageCount = func(where string) int {
		time.Sleep(100 * time.Millisecond) // 等异步写入
		var n int
		d.QueryRow("SELECT COUNT(*) FROM usage_events " + where).Scan(&n)
		return n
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

var usageCount func(where string) int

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
		t.Fatalf("响应头不对: %v", resp.Header)
	}
	if n := usageCount("WHERE status=200 AND completion_tokens=5 AND provider_id=1"); n != 1 {
		t.Fatalf("应记录 1 条用量, got %d", n)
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
	if n := usageCount("WHERE status=200 AND completion_tokens=5"); n != 1 {
		t.Fatalf("流式用量应记录 1 条, got %d", n)
	}
}

func TestAuthAndAllowlist(t *testing.T) {
	_, do := newEnv(t, setup{allowlist: `["other-model"]`})
	resp := do("/v1/chat/completions", chatBody, map[string]string{"Authorization": "Bearer wrong"})
	if resp.StatusCode != 401 {
		t.Fatalf("错误 key 应 401, got %d", resp.StatusCode)
	}
	resp = do("/v1/chat/completions", chatBody, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("不在白名单应 403, got %d", resp.StatusCode)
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
		t.Fatalf("应 3 个 200 + 3 个 429: %v", codes)
	}
	if last.Header.Get("Retry-After") == "" {
		t.Fatal("429 应带 Retry-After")
	}
}

// 主供应商宕机 -> 重试切换到备用，客户端无感知。
func TestFailoverToBackup(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	resp := do("/v1/chat/completions", chatBody, nil)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock-1" {
		t.Fatalf("应切换到 mock-1: status=%d provider=%s body=%s", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), body)
	}
}

// 连续失败后熔断器打开：主供应商不再被调用。
func TestBreakerStopsCallingDownProvider(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	for i := 0; i < 30; i++ {
		readAll(t, do("/v1/chat/completions", chatBody, nil))
	}
	before := e.mocks[0].Requests()
	for i := 0; i < 10; i++ {
		if r := do("/v1/chat/completions", chatBody, nil); r.StatusCode != 200 {
			t.Fatalf("熔断期间仍应成功（走备用）, got %d", r.StatusCode)
		}
	}
	if after := e.mocks[0].Requests(); after != before {
		t.Fatalf("熔断后不应再请求主供应商: before=%d after=%d", before, after)
	}
}

// 上游挂住（不返回响应头）-> 超时 -> 切换备用。
func TestHangTriggersTimeoutAndFailover(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2, header: 200 * time.Millisecond})
	e.mocks[0].SetFaults(mockprovider.Faults{Hang: true})
	resp := do("/v1/chat/completions", chatBody, nil)
	readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock-1" {
		t.Fatalf("status=%d provider=%s", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"))
	}
}

// 所有供应商都失败 -> 502；4xx 原样透传且不重试。
func TestAllFailAnd4xxPassthrough(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})
	e.mocks[1].SetFaults(mockprovider.Faults{Down: true})
	if r := do("/v1/chat/completions", chatBody, nil); r.StatusCode != 502 {
		t.Fatalf("全部失败应 502, got %d", r.StatusCode)
	}
	e.mocks[0].SetFaults(mockprovider.Faults{ErrorRate: 1, ErrorStatus: 400})
	r0 := e.mocks[0].Requests()
	if r := do("/v1/chat/completions", chatBody, nil); r.StatusCode != 400 {
		t.Fatalf("上游 400 应透传, got %d", r.StatusCode)
	}
	if e.mocks[0].Requests() != r0+1 {
		t.Fatal("4xx 不应重试")
	}
}

// 首字节之后上游断开：不重试、不切换，客户端收到错误事件，上游只被调用一次。
func TestNoRetryAfterFirstByte(t *testing.T) {
	e, do := newEnv(t, setup{providers: 2})
	e.mocks[0].SetFaults(mockprovider.Faults{BreakStreamAfter: 2})
	resp := do("/v1/chat/completions", streamBody, nil)
	body := readAll(t, resp)
	if !strings.Contains(body, `"type":"upstream_error"`) {
		t.Fatalf("应收到错误事件: %s", body)
	}
	if e.mocks[0].Requests() != 1 || e.mocks[1].Requests() != 0 {
		t.Fatalf("首字节后不应重试/切换: a=%d b=%d", e.mocks[0].Requests(), e.mocks[1].Requests())
	}
}

// 10 个并发请求用同一个 Idempotency-Key：上游恰好被调用 1 次。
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
		t.Fatalf("上游调用=%d codes=%v", e.mocks[0].Requests(), codes)
	}
	// 完成之后再来：直接重放，上游仍然只被调用 1 次
	resp := do("/v1/chat/completions", chatBody, map[string]string{"Idempotency-Key": "abc"})
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("Idempotent-Replayed") != "true" || !strings.Contains(body, "completion_tokens") {
		t.Fatalf("应重放: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	if e.mocks[0].Requests() != 1 {
		t.Fatal("重放不应再调上游")
	}
	// 同一个 key 换内容 -> 422
	resp = do("/v1/chat/completions", strings.Replace(chatBody, "hello", "bye", 1), map[string]string{"Idempotency-Key": "abc"})
	if resp.StatusCode != 422 {
		t.Fatalf("内容不同应 422, got %d", resp.StatusCode)
	}
}

// 流式响应也能被幂等重放。
func TestIdempotencyStreamReplay(t *testing.T) {
	e, do := newEnv(t, setup{idem: true})
	first := readAll(t, do("/v1/chat/completions", streamBody, map[string]string{"Idempotency-Key": "s1"}))
	resp := do("/v1/chat/completions", streamBody, map[string]string{"Idempotency-Key": "s1"})
	second := readAll(t, resp)
	if resp.Header.Get("Idempotent-Replayed") != "true" || second != first || e.mocks[0].Requests() != 1 {
		t.Fatalf("流式重放不一致 replayed=%s calls=%d", resp.Header.Get("Idempotent-Replayed"), e.mocks[0].Requests())
	}
}

// 客户端中途断开 -> 上游请求随之被取消（不再白白生成、白白付费）。
func TestClientDisconnectCancelsUpstream(t *testing.T) {
	e, _ := newEnv(t, setup{})
	e.mocks[0].SetFaults(mockprovider.Faults{TokensPerSec: 5}) // 慢速输出，整条流约 3 秒
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.gw.URL+"/v1/chat/completions", strings.NewReader(streamBody))
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Scan() // 读到第一行就断开
	if e.mocks[0].Active() != 1 {
		t.Fatalf("断开前上游应有 1 个进行中的请求, got %d", e.mocks[0].Active())
	}
	cancel()
	resp.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for e.mocks[0].Active() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("客户端断开后上游请求没有被取消")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := usageCount("WHERE status=499"); n != 1 {
		t.Fatalf("断开应记录 status=499 一条, got %d", n)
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
	resp, _ = http.Get(e.gw.URL + "/metrics")
	if b := readAll(t, resp); !strings.Contains(b, "gw_requests_total") && !strings.Contains(b, "go_goroutines") {
		t.Fatal("metrics 无内容")
	}
}
