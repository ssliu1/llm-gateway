package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/api"
	"github.com/ssliu1/llm-gateway/internal/observability"
)

// get returns the status and body of a GET request.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// Clients reach the public routes, so they must not include /metrics; the metrics listener serves only /metrics.
func TestMetricsAreOnTheirOwnListener(t *testing.T) {
	metrics := observability.NewMetrics()
	public := httptest.NewServer((&api.Handler{Metrics: metrics}).Routes())
	defer public.Close()
	metricsSrv, err := startMetricsServer("127.0.0.1:0", metrics)
	if err != nil {
		t.Fatal(err)
	}
	defer metricsSrv.Close()
	metricsURL := "http://" + metricsSrv.Addr

	if code, _ := get(t, public.URL+"/healthz"); code != http.StatusOK {
		t.Errorf("public /healthz = %d, want 200", code)
	}
	for _, path := range []string{"/metrics", "//metrics", "/%6detrics", "/metrics/"} {
		if code, body := get(t, public.URL+path); code != http.StatusNotFound || strings.Contains(body, "gw_") {
			t.Errorf("public %s = %d, want 404 without metrics", path, code)
		}
	}

	if code, body := get(t, metricsURL+"/metrics"); code != http.StatusOK || !strings.Contains(body, "gw_api_requests_total 0") {
		t.Errorf("metrics listener /metrics = %d, want 200 with gw_api_requests_total", code)
	}
	if code, _ := get(t, metricsURL+"/healthz"); code != http.StatusNotFound {
		t.Errorf("metrics listener /healthz = %d, want 404: it serves nothing but /metrics", code)
	}
}

// An address that is already in use must stop startup instead of leaving the gateway without metrics.
func TestMetricsListenerReportsAddressInUse(t *testing.T) {
	first, err := startMetricsServer("127.0.0.1:0", observability.NewMetrics())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := startMetricsServer(first.Addr, observability.NewMetrics()); err == nil {
		second.Close()
		t.Fatal("a second listener on the same address did not fail")
	}
}

// The default output limit must be one a client could set: with 0 nothing would be reserved for the output.
func TestDefaultMaxTokensSetting(t *testing.T) {
	for value, want := range map[string]int{"": 4096, "1": 1, "1024": 1024, "32768": 32768, "0": 0, "-1": 0, "32769": 0} {
		t.Setenv("DEFAULT_MAX_TOKENS", value)
		opt, err := requestOptions()
		if want == 0 {
			if err == nil {
				t.Errorf("DEFAULT_MAX_TOKENS=%q was accepted", value)
			}
			continue
		}
		if err != nil || opt.DefaultMaxTokens != want {
			t.Errorf("DEFAULT_MAX_TOKENS=%q: got %d (%v), want %d", value, opt.DefaultMaxTokens, err, want)
		}
	}
}

func TestNonStreamTimeoutSetting(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 2 * time.Minute, "900": 15 * time.Minute, "0": 0, "-5": 0} {
		t.Setenv("UPSTREAM_NON_STREAM_TIMEOUT_SEC", value)
		opt, err := requestOptions()
		if (err == nil) != (want > 0) || (err == nil && opt.NonStreamTimeout != want) {
			t.Errorf("UPSTREAM_NON_STREAM_TIMEOUT_SEC=%q: got %v (%v), want %v", value, opt.NonStreamTimeout, err, want)
		}
	}
}

func TestRunIdleSetting(t *testing.T) {
	for value, want := range map[string]time.Duration{"": time.Hour, "60": time.Minute, "0": 0, "-5": 0} {
		t.Setenv("RUN_IDLE_SEC", value)
		if got, err := runIdleTime(); got != want || (err == nil) != (want > 0) {
			t.Errorf("RUN_IDLE_SEC=%q: got %v (%v), want %v", value, got, err, want)
		}
	}
}

// The stack for real use must not start with a secret that everybody can read in the repository.
func TestOwnSecretsRequired(t *testing.T) {
	set := func(require, master, jwt, password string) {
		t.Setenv("REQUIRE_OWN_SECRETS", require)
		t.Setenv("MASTER_KEY", master)
		t.Setenv("ADMIN_JWT_SECRET", jwt)
		t.Setenv("ADMIN_PASSWORD", password)
	}
	set("true", "own-master", "own-jwt", "own-password")
	if err := checkSecrets(); err != nil {
		t.Errorf("own secrets refused: %v", err)
	}
	for name, public := range publicSecrets {
		for _, bad := range []string{public, ""} {
			set("true", "own-master", "own-jwt", "own-password")
			t.Setenv(name, bad)
			err := checkSecrets()
			if err == nil || !strings.Contains(err.Error(), name) || (bad != "" && strings.Contains(err.Error(), bad)) {
				t.Errorf("%s=%q: got %v, want an error with the name but not the value", name, bad, err)
			}
		}
	}
	set("", publicSecrets["MASTER_KEY"], publicSecrets["ADMIN_JWT_SECRET"], publicSecrets["ADMIN_PASSWORD"])
	if err := checkSecrets(); err != nil {
		t.Errorf("the demo must still start: %v", err)
	}
	compose, err := os.ReadFile("../../deploy/docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	for name, public := range publicSecrets {
		if !strings.Contains(string(compose), name+":-"+public+"}") {
			t.Errorf("%s: the example value in docker-compose.yml changed, update publicSecrets", name)
		}
	}
}
