package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/billing"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/crypto"
	"github.com/ssliu1/llm-gateway/internal/testutil"
	"github.com/ssliu1/llm-gateway/internal/usage"
)

type env struct {
	t     *testing.T
	srv   *Server
	ts    *httptest.Server
	token string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db := testutil.NewMySQL(t)
	rdb := testutil.NewRedis(t)
	key, _ := crypto.GenerateKey()
	c, _ := crypto.New(key)
	s := &Server{DB: db, RDB: rdb, Billing: billing.New(db), Cipher: c, JWTSecret: []byte("s"), TokenTTL: time.Hour}
	ts := httptest.NewServer(s.Routes())
	t.Cleanup(ts.Close)
	if err := EnsureAdmin(context.Background(), db, "root", "pw"); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, srv: s, ts: ts}
	var out struct{ Token string }
	if st := e.call("POST", "/admin/api/login", map[string]string{"username": "root", "password": "pw"}, &out, false); st != 200 {
		t.Fatalf("login status %d", st)
	}
	e.token = out.Token
	return e
}

// call sends a JSON request and decodes the JSON response into out (if not nil). It returns the HTTP status.
func (e *env) call(method, path string, body, out any, auth bool) int {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	if auth {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			e.t.Fatalf("%s %s: bad JSON %q", method, path, raw)
		}
	}
	return resp.StatusCode
}

func (e *env) do(method, path string, body, out any) int {
	return e.call(method, path, body, out, true)
}

func TestAuthRequired(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/admin/api/orgs", "/admin/api/overview", "/admin/api/audit", "/admin/api/providers"} {
		if st := e.call("GET", p, nil, nil, false); st != 401 {
			t.Errorf("%s without token: %d", p, st)
		}
	}
	if st := e.call("POST", "/admin/api/login", map[string]string{"username": "root", "password": "bad"}, nil, false); st != 401 {
		t.Errorf("bad login: %d", st)
	}
}

func TestTenantFlowTopUpKeysAndAudit(t *testing.T) {
	e := newEnv(t)
	var org struct{ ID int64 }
	if st := e.do("POST", "/admin/api/orgs", map[string]string{"name": "Acme"}, &org); st != 201 {
		t.Fatalf("create org: %d", st)
	}
	if st := e.do("POST", "/admin/api/orgs", map[string]string{"name": "Acme"}, nil); st != 409 {
		t.Fatalf("duplicate org must be 409, got %d", st)
	}
	var proj struct{ ID int64 }
	if st := e.do("POST", "/admin/api/projects", map[string]any{"org_id": org.ID, "name": "web"}, &proj); st != 201 {
		t.Fatalf("create project: %d", st)
	}

	// Top-up with the same ref twice credits once.
	path := "/admin/api/orgs/" + itoa(org.ID) + "/topup"
	e.do("POST", path, map[string]any{"amount_micros": 5_000_000, "ref": "r1"}, nil)
	e.do("POST", path, map[string]any{"amount_micros": 5_000_000, "ref": "r1"}, nil)
	var orgs []orgView
	e.do("GET", "/admin/api/orgs", nil, &orgs)
	if len(orgs) != 1 || orgs[0].BalanceMicros != 5_000_000 || orgs[0].Projects != 1 {
		t.Fatalf("orgs: %+v", orgs)
	}
	if st := e.do("POST", path, map[string]any{"amount_micros": -1}, nil); st != 400 {
		t.Fatalf("negative top-up: %d", st)
	}

	// The key secret is returned once, and the stored view never contains it; snapshot sees the key after Bump.
	var created struct {
		Key    keyView
		Secret string
	}
	if st := e.do("POST", "/admin/api/keys", map[string]any{"project_id": proj.ID, "rpm": 60, "model_allowlist": []string{"chat-default"}}, &created); st != 201 {
		t.Fatalf("create key: %d", st)
	}
	if !strings.HasPrefix(created.Secret, "sk-gw-") || created.Key.RPM != 60 || len(created.Key.ModelAllowlist) != 1 {
		t.Fatalf("created: %+v", created)
	}
	snap, err := config.Load(context.Background(), e.srv.DB)
	if err != nil || snap.Version < 1 {
		t.Fatalf("config version must be bumped: %v %+v", err, snap)
	}
	var keys []keyView
	e.do("GET", "/admin/api/keys", nil, &keys)
	raw, _ := json.Marshal(keys)
	if strings.Contains(string(raw), created.Secret) {
		t.Fatal("list must not contain the plaintext key")
	}

	var patched keyView
	if st := e.do("PATCH", "/admin/api/keys/"+itoa(created.Key.ID), map[string]any{"disabled": true}, &patched); st != 200 || !patched.Disabled {
		t.Fatalf("disable: %d %+v", st, patched)
	}
	if st := e.do("PATCH", "/admin/api/keys/999999", map[string]any{"disabled": true}, nil); st != 404 {
		t.Fatalf("missing key: %d", st)
	}

	var audit struct {
		Total int
		Items []struct{ Action, Admin, Target string }
	}
	e.do("GET", "/admin/api/audit", nil, &audit)
	var got []string
	for _, it := range audit.Items {
		got = append(got, it.Action)
		if it.Admin != "root" {
			t.Errorf("audit admin: %+v", it)
		}
	}
	// The repeated top-up (same ref) is credited once but both attempts are audited.
	want := "key.disable key.create org.topup org.topup project.create org.create"
	if strings.Join(got, " ") != want {
		t.Fatalf("audit actions (newest first):\n got %v\nwant %s", got, want)
	}
}

func TestProviderSecretNeverLeaks(t *testing.T) {
	e := newEnv(t)
	var p providerView
	if st := e.do("POST", "/admin/api/providers", map[string]any{
		"name": "openai", "kind": "openai_compat", "base_url": "https://api.example.com", "secret": "sk-very-secret"}, &p); st != 201 {
		t.Fatalf("create provider: %d", st)
	}
	if !p.HasSecret {
		t.Fatal("has_secret must be true")
	}
	e.do("PATCH", "/admin/api/providers/"+itoa(p.ID), map[string]any{"secret": "sk-rotated-secret"}, nil)

	// Nothing the API returns may contain either value, including the audit log.
	for _, path := range []string{"/admin/api/providers", "/admin/api/audit"} {
		req, _ := http.NewRequest("GET", e.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		resp, _ := http.DefaultClient.Do(req)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(b), "sk-very-secret") || strings.Contains(string(b), "sk-rotated-secret") {
			t.Fatalf("%s leaks a credential: %s", path, b)
		}
	}
	// In the database it is encrypted, and the snapshot decrypts it.
	var stored string
	e.srv.DB.QueryRow("SELECT secret_enc FROM providers WHERE id = ?", p.ID).Scan(&stored)
	if !crypto.IsEncrypted(stored) || strings.Contains(stored, "rotated") {
		t.Fatalf("stored value: %s", stored)
	}
	snap, err := config.LoadWith(context.Background(), e.srv.DB, e.srv.Cipher.Decrypt)
	if err != nil || snap.Providers[p.ID].Secret != "sk-rotated-secret" {
		t.Fatalf("snapshot: %v", err)
	}
	if st := e.do("POST", "/admin/api/providers", map[string]any{"name": "x", "kind": "bogus", "base_url": "http://a"}, nil); st != 400 {
		t.Fatalf("bad kind: %d", st)
	}
}

func TestModelRoutesAndPrices(t *testing.T) {
	e := newEnv(t)
	var p providerView
	e.do("POST", "/admin/api/providers", map[string]any{"name": "m", "kind": "mock", "base_url": "http://m"}, &p)
	var m struct{ ID int64 }
	if st := e.do("POST", "/admin/api/models", map[string]any{"alias": "chat"}, &m); st != 201 {
		t.Fatalf("create model: %d", st)
	}
	var out modelView
	routes := []map[string]any{{"provider_id": p.ID, "upstream_model": "gpt-x", "priority": 0, "weight": 3}}
	if st := e.do("PUT", "/admin/api/models/"+itoa(m.ID)+"/routes", routes, &out); st != 200 || len(out.Routes) != 1 || out.Routes[0].Weight != 3 {
		t.Fatalf("put routes: %d %+v", st, out)
	}
	// An invalid replacement must roll back and leave the old routes untouched.
	bad := []map[string]any{{"provider_id": 424242, "upstream_model": "x"}}
	if st := e.do("PUT", "/admin/api/models/"+itoa(m.ID)+"/routes", bad, nil); st != 400 {
		t.Fatalf("unknown provider: %d", st)
	}
	var models []modelView
	e.do("GET", "/admin/api/models", nil, &models)
	if len(models) != 1 || len(models[0].Routes) != 1 {
		t.Fatalf("routes must be unchanged after a failed replace: %+v", models)
	}
	if st := e.do("POST", "/admin/api/prices", map[string]any{"provider_id": p.ID, "upstream_model": "gpt-x",
		"input_per_mtok_micros": 1_000_000, "output_per_mtok_micros": 2_000_000}, nil); st != 201 {
		t.Fatalf("create price: %d", st)
	}
	var prices []priceView
	e.do("GET", "/admin/api/prices", nil, &prices)
	if len(prices) != 1 || prices[0].ProviderName != "m" || prices[0].CachedInputPerMtok != nil {
		t.Fatalf("prices: %+v", prices)
	}

	// The cached-input price is optional, may be 0, and may not be higher than the input price.
	for cached, want := range map[int64]int{0: 201, 20_000: 201, 1_000_000: 201, 1_000_001: 400, -1: 400} {
		if st := e.do("POST", "/admin/api/prices", map[string]any{"provider_id": p.ID, "upstream_model": "cached-" + itoa(cached),
			"input_per_mtok_micros": 1_000_000, "cached_input_per_mtok_micros": cached, "output_per_mtok_micros": 2_000_000}, nil); st != want {
			t.Errorf("cached price %d: status %d, want %d", cached, st, want)
		}
	}
	e.do("GET", "/admin/api/prices", nil, &prices)
	if len(prices) != 4 {
		t.Fatalf("want 4 price rows, got %+v", prices)
	}
	for _, x := range prices {
		if x.UpstreamModel != "gpt-x" && (x.CachedInputPerMtok == nil || "cached-"+itoa(*x.CachedInputPerMtok) != x.UpstreamModel) {
			t.Errorf("cached price of %s: %v", x.UpstreamModel, x.CachedInputPerMtok)
		}
	}
}

func TestUsageEndpoints(t *testing.T) {
	e := newEnv(t)
	var org struct{ ID int64 }
	e.do("POST", "/admin/api/orgs", map[string]string{"name": "Acme"}, &org)
	var proj struct{ ID int64 }
	e.do("POST", "/admin/api/projects", map[string]any{"org_id": org.ID, "name": "web"}, &proj)
	var k struct{ Key keyView }
	e.do("POST", "/admin/api/keys", map[string]any{"project_id": proj.ID}, &k)

	now := time.Now().UTC().Add(-10 * time.Minute)
	for i, st := range []int{200, 200, 200, 502} {
		_, err := e.srv.DB.Exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, prompt_tokens, cached_prompt_tokens,
			completion_tokens, cost_micros, latency_ms, status, created_at) VALUES (?, ?, ?, ?, 'chat-default', 10, 8, 5, 100, ?, ?, ?)`,
			"req-"+itoa(int64(i)), k.Key.ID, proj.ID, org.ID, 100*(i+1), st, now)
		if err != nil {
			t.Fatal(err)
		}
	}
	var ov struct {
		Totals struct {
			Requests   int64   `json:"requests"`
			Errors     int64   `json:"errors"`
			ErrorRate  float64 `json:"error_rate"`
			CostMicros int64   `json:"cost_micros"`
			P99        int64   `json:"p99_latency_ms"`
		}
		Previous struct {
			Requests int64 `json:"requests"`
			Errors   int64 `json:"errors"`
		}
		Series  []hourPoint
		ByModel []struct{ Model string } `json:"by_model"`
	}
	// One event in the window before the selected 24 hours feeds the period-over-period numbers.
	if _, err := e.srv.DB.Exec(`INSERT INTO usage_events (request_id, key_id, project_id, org_id, model_alias, prompt_tokens,
		completion_tokens, cost_micros, latency_ms, status, created_at) VALUES ('req-old', ?, ?, ?, 'chat-default', 1, 1, 10, 50, 502, ?)`,
		k.Key.ID, proj.ID, org.ID, time.Now().UTC().Add(-30*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := usage.Backfill(context.Background(), e.srv.DB); err != nil {
		t.Fatal(err)
	}
	if st := e.do("GET", "/admin/api/overview", nil, &ov); st != 200 {
		t.Fatalf("overview: %d", st)
	}
	if ov.Totals.Requests != 4 || ov.Totals.Errors != 1 || ov.Totals.ErrorRate != 0.25 || ov.Totals.CostMicros != 400 {
		t.Fatalf("totals: %+v", ov.Totals)
	}
	if ov.Previous.Requests != 1 || ov.Previous.Errors != 1 {
		t.Fatalf("previous period: %+v", ov.Previous)
	}
	if ov.Totals.P99 != 300 { // successful requests only: latencies 100, 200, 300
		t.Fatalf("p99 over successful requests expected 300, got %d", ov.Totals.P99)
	}
	if len(ov.Series) == 0 || len(ov.ByModel) != 1 {
		t.Fatalf("series/by_model: %+v %+v", ov.Series, ov.ByModel)
	}

	// The one-hour view reads the detail table and groups by minute.
	var hourView struct {
		Bucket string
		Totals struct{ Requests, Errors int64 }
		Series []hourPoint
	}
	if st := e.do("GET", "/admin/api/overview?minutes=60", nil, &hourView); st != 200 {
		t.Fatalf("overview minutes: %d", st)
	}
	if hourView.Bucket != "minute" || hourView.Totals.Requests != 4 || hourView.Totals.Errors != 1 || len(hourView.Series) != 1 || hourView.Series[0].Requests != 4 {
		t.Fatalf("one-hour view: %+v", hourView)
	}

	var sum []summaryRow
	for _, g := range []string{"model", "key", "project", "org", "day", "hour", "provider"} {
		if st := e.do("GET", "/admin/api/usage/summary?group_by="+g, nil, &sum); st != 200 || len(sum) != 1 || sum[0].Requests != 4 || sum[0].TokensInCached != 32 {
			t.Fatalf("group_by=%s: %d %+v", g, st, sum)
		}
	}
	if st := e.do("GET", "/admin/api/usage/summary?group_by=1;DROP TABLE x", nil, nil); st != 400 {
		t.Fatalf("unknown group_by must be rejected: %d", st)
	}

	var ev struct {
		Total int
		Items []struct {
			RequestID    string `json:"request_id"`
			CachedPrompt int    `json:"cached_prompt_tokens"`
			Status       int
		}
	}
	e.do("GET", "/admin/api/usage/events?result=error", nil, &ev)
	if ev.Total != 1 || ev.Items[0].Status != 502 || ev.Items[0].CachedPrompt != 8 {
		t.Fatalf("error filter: %+v", ev)
	}
	e.do("GET", "/admin/api/usage/events?limit=2", nil, &ev)
	if ev.Total != 4 || len(ev.Items) != 2 {
		t.Fatalf("paging: %+v", ev)
	}

	req, _ := http.NewRequest("GET", e.ts.URL+"/admin/api/usage/export.csv?group_by=model", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, _ := http.DefaultClient.Do(req)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/csv") || !strings.Contains(string(b), "chat-default,4,0,1,40,20,400,0.000400") {
		t.Fatalf("csv: %q", b)
	}
}

func TestCSVFormulaInjectionDefused(t *testing.T) {
	if csvSafe("=cmd|' /C calc'!A0") != "'=cmd|' /C calc'!A0" || csvSafe("normal") != "normal" {
		t.Fatal("csvSafe")
	}
}

func itoa(n int64) string { return strings.TrimSpace(strings.Join([]string{jsonNum(n)}, "")) }

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }
