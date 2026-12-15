package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

// ---- topology ----

// topologyProvider is one provider node of the topology graph.
type topologyProvider struct {
	providerView
	Requests60s int     `json:"requests_60s"`
	Errors60s   int     `json:"errors_60s"` // upstream failures only (5xx and timeouts)
	RPS5s       float64 `json:"rps_5s"`
	Errors5s    int     `json:"errors_5s"`
}

// breakerEventView is one entry of the breaker log with the provider name resolved.
type breakerEventView struct {
	Time     time.Time `json:"time"`
	Provider string    `json:"provider"`
	From     string    `json:"from"`
	To       string    `json:"to"`
}

type trafficCount struct{ n, errs, clientErrs int }

// topology returns what the live topology view draws: every enabled provider with its breaker state, probe result and
// recent traffic, plus the traffic answered from the cache and the totals. Traffic numbers come from the in-memory
// feed, so they describe this gateway instance over the last minute.
func (s *Server) topology(w http.ResponseWriter, r *http.Request, _ Claims) {
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT id, name, kind, base_url, secret_enc IS NOT NULL AND secret_enc <> '', enabled FROM providers WHERE enabled = 1 ORDER BY id`)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()

	now := time.Now()
	var last60, last5 map[string]trafficCount
	if s.Live != nil {
		last60, last5 = counts(s, 60*time.Second, now), counts(s, 5*time.Second, now)
	}
	out := []topologyProvider{}
	names := map[int64]string{}
	for rows.Next() {
		var p topologyProvider
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.HasSecret, &p.Enabled); err != nil {
			serverErr(w, err)
			return
		}
		names[p.ID] = p.Name
		s.fillHealth(&p.providerView)
		p.Requests60s, p.Errors60s = last60[p.Name].n, last60[p.Name].errs
		p.RPS5s, p.Errors5s = float64(last5[p.Name].n)/5, last5[p.Name].errs
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		serverErr(w, err)
		return
	}
	var total trafficCount
	for _, v := range last60 {
		total.n += v.n
		total.errs += v.errs
		total.clientErrs += v.clientErrs
	}
	events := []breakerEventView{}
	if s.Live != nil {
		for _, e := range s.Live.BreakerEvents() {
			name, ok := names[e.ProviderID]
			if !ok {
				name = fmt.Sprintf("provider-%d", e.ProviderID)
			}
			events = append(events, breakerEventView{Time: e.Time, Provider: name, From: e.From, To: e.To})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"providers": out,
		"cache":     map[string]any{"requests_60s": last60["cache"].n, "rps_5s": float64(last5["cache"].n) / 5},
		// Health is judged by upstream errors only; client errors (4xx) are reported on the side.
		"gateway": map[string]any{
			"requests_60s": total.n, "errors_60s": total.errs, "client_errors_60s": total.clientErrs,
			"rps_5s": float64(sumCounts(last5)) / 5,
		},
		"breaker_events": events,
		"timeline":       s.timeline(now),
	})
}

func counts(s *Server, window time.Duration, now time.Time) map[string]trafficCount {
	out := map[string]trafficCount{}
	for name, st := range s.Live.ProviderStats(window, now) {
		out[name] = trafficCount{st.Requests, st.Errors, st.ClientErrors}
	}
	return out
}

func sumCounts(m map[string]trafficCount) int {
	n := 0
	for _, v := range m {
		n += v.n
	}
	return n
}

// ---- chaos ----

// chaosTarget is one mock provider endpoint that faults can be injected into. Several providers can share an endpoint.
type chaosTarget struct {
	BaseURL   string               `json:"base_url"`
	Providers []string             `json:"providers"`
	Reachable bool                 `json:"reachable"`
	Faults    *mockprovider.Faults `json:"faults"`
}

var chaosClient = &http.Client{Timeout: 3 * time.Second}

// chaosTargets lists the endpoints of enabled providers of kind "mock". Only these may receive faults, so the chaos
// API can never be used to send requests to arbitrary addresses.
func (s *Server) chaosTargets(ctx context.Context) ([]chaosTarget, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT name, base_url FROM providers WHERE kind = 'mock' AND enabled = 1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byURL := map[string]*chaosTarget{}
	var order []string
	for rows.Next() {
		var name, url string
		if err := rows.Scan(&name, &url); err != nil {
			return nil, err
		}
		url = strings.TrimRight(url, "/")
		t, ok := byURL[url]
		if !ok {
			t = &chaosTarget{BaseURL: url}
			byURL[url] = t
			order = append(order, url)
		}
		t.Providers = append(t.Providers, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]chaosTarget, 0, len(order))
	for _, u := range order {
		out = append(out, *byURL[u])
	}
	return out, nil
}

// readFaults asks a mock provider which faults are active.
func readFaults(ctx context.Context, baseURL string) (*mockprovider.Faults, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/admin/faults", nil)
	if err != nil {
		return nil, err
	}
	resp, err := chaosClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mock provider answered %d", resp.StatusCode)
	}
	var f mockprovider.Faults
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return nil, err
	}
	return &f, nil
}

// chaosList returns the injectable endpoints with their current faults.
func (s *Server) chaosList(w http.ResponseWriter, r *http.Request, _ Claims) {
	if !s.ChaosEnabled {
		writeErr(w, http.StatusNotFound, "chaos is disabled; it is only available in development and demo mode")
		return
	}
	targets, err := s.chaosTargets(r.Context())
	if err != nil {
		serverErr(w, err)
		return
	}
	for i := range targets {
		f, err := readFaults(r.Context(), targets[i].BaseURL)
		targets[i].Reachable = err == nil
		targets[i].Faults = f
	}
	sort.SliceStable(targets, func(i, j int) bool { return targets[i].Providers[0] < targets[j].Providers[0] })
	writeJSON(w, http.StatusOK, targets)
}

// chaosInject replaces the faults of one mock endpoint (an all-zero body clears them) and records the change in the audit log.
func (s *Server) chaosInject(w http.ResponseWriter, r *http.Request, who Claims) {
	if !s.ChaosEnabled {
		writeErr(w, http.StatusNotFound, "chaos is disabled; it is only available in development and demo mode")
		return
	}
	var in struct {
		BaseURL string              `json:"base_url"`
		Faults  mockprovider.Faults `json:"faults"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.BaseURL = strings.TrimRight(in.BaseURL, "/")
	targets, err := s.chaosTargets(r.Context())
	if err != nil {
		serverErr(w, err)
		return
	}
	allowed := false
	for _, t := range targets {
		allowed = allowed || t.BaseURL == in.BaseURL
	}
	if !allowed {
		writeErr(w, http.StatusBadRequest, "base_url is not the endpoint of an enabled mock provider")
		return
	}
	before, _ := readFaults(r.Context(), in.BaseURL)
	body, _ := json.Marshal(in.Faults)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, in.BaseURL+"/admin/faults", bytes.NewReader(body))
	if err != nil {
		serverErr(w, err)
		return
	}
	resp, err := chaosClient.Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "mock provider is not reachable: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		writeErr(w, http.StatusBadGateway, fmt.Sprintf("mock provider answered %d: %s", resp.StatusCode, strings.TrimSpace(string(msg))))
		return
	}
	s.audit(r.Context(), who, "chaos.inject", "mock:"+in.BaseURL, before, in.Faults)
	writeJSON(w, http.StatusOK, in.Faults)
}

// timelineBuckets and timelineBucket define the request-rate history the Chaos page charts: 30 points of 3 seconds.
const (
	timelineBuckets = 30
	timelineBucket  = 3 * time.Second
)

// timeline returns per-provider request counts per bucket for the rate chart, so the chart is already filled when
// the page opens instead of starting empty.
func (s *Server) timeline(now time.Time) map[string]any {
	counts := map[string][]int{}
	if s.Live != nil {
		counts = s.Live.Timeline(timelineBucket, timelineBuckets, now)
	}
	return map[string]any{"bucket_sec": int(timelineBucket / time.Second), "end": now, "counts": counts}
}
