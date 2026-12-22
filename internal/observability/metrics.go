// Package observability provides Prometheus metrics and logging.
package observability

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics defines all metrics in one place. It uses its own Registry so tests can create instances freely without duplicate-registration panics.
type Metrics struct {
	Reg            *prometheus.Registry
	Requests       *prometheus.CounterVec   // model, provider, status
	Duration       *prometheus.HistogramVec // model
	TTFT           *prometheus.HistogramVec // model
	Tokens         *prometheus.CounterVec   // model, type(prompt|completion)
	RateLimited    *prometheus.CounterVec   // reason(rpm|tpm|concurrency|run_budget|budget_daily|budget_monthly|balance), budgets also with _busy
	Failover       *prometheus.CounterVec   // from_provider
	UsageDropped   prometheus.Counter
	UsageEstimated *prometheus.CounterVec // provider, status; requests charged by estimate
	IdemReplays    prometheus.Counter
	CacheHits      prometheus.Counter
	ProviderUp     *prometheus.GaugeVec // provider: 1 when the last health probe succeeded
	ProbeLatency   *prometheus.GaugeVec // provider: last probe latency in seconds
	ConfigVersion  prometheus.Gauge
	Cost           *prometheus.CounterVec // model; micro-units charged
	LimiterDegrade prometheus.Counter     // times the local fallback limiter was used because Redis was down
	// BalanceFallback counts balance reservations made in MySQL because the Redis copy could not be used.
	BalanceFallback prometheus.Counter
	// SemanticLookups counts semantic-cache lookups by result: hit, miss or error (embedding or Redis failed).
	SemanticLookups *prometheus.CounterVec
	// SemanticLookup is the time a semantic lookup adds to a request (embedding call, bucket scan, entry read).
	SemanticLookup prometheus.Histogram
	// APIRequests counts every request received on the proxied API, whatever its outcome. It has no labels, so it is
	// exported (as 0) from the moment the process starts; the HPA scales on its per-pod rate, and a pod that has not
	// served anything yet must still report a value. Requests above only has a series after the first request.
	APIRequests prometheus.Counter
}

// NewMetrics creates the gateway metrics on a private registry.
func NewMetrics() *Metrics {
	m := &Metrics{
		Reg: prometheus.NewRegistry(),
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_requests_total", Help: "Requests handled by the gateway"}, []string{"model", "provider", "status"}),
		Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gw_request_duration_seconds", Help: "Total request duration",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}}, []string{"model"}),
		TTFT: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gw_ttft_seconds", Help: "Time to first byte of streaming requests",
			Buckets: []float64{.01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}}, []string{"model"}),
		Tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_tokens_total", Help: "Token count"}, []string{"model", "type"}),
		RateLimited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_ratelimit_rejected_total", Help: "Requests rejected by rate limiting"}, []string{"reason"}),
		Failover: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_failover_total", Help: "Failover / retry attempts"}, []string{"from_provider"}),
		UsageDropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gw_usage_events_dropped_total", Help: "Usage events dropped because the queue was full"}),
		UsageEstimated: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_usage_estimated_total", Help: "Requests whose tokens, and so their charge, were estimated because the provider reported no usage (status 200) or the stream was cut before it did"}, []string{"provider", "status"}),
		IdemReplays: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gw_idempotent_replays_total", Help: "Idempotent replays"}),
		ProviderUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gw_provider_up", Help: "1 if the last active health probe of the provider succeeded"}, []string{"provider"}),
		ProbeLatency: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gw_provider_probe_latency_seconds", Help: "Latency of the last health probe"}, []string{"provider"}),
		ConfigVersion: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gw_config_version", Help: "Version of the config snapshot in use"}),
		CacheHits: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gw_cache_hits_total", Help: "Responses served from the exact-match cache"}),
		Cost: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_cost_micros_total", Help: "Money charged, in micro-units"}, []string{"model"}),
		LimiterDegrade: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gw_ratelimit_degraded_total", Help: "Times the local fallback limiter was used because Redis was unavailable"}),
		APIRequests: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gw_api_requests_total", Help: "Requests received on the proxied API endpoints, all outcomes"}),
		BalanceFallback: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gw_balance_mysql_fallback_total", Help: "Balance reservations made in MySQL because Redis could not be used"}),
		SemanticLookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_semantic_cache_lookups_total", Help: "Semantic cache lookups after an exact-cache miss, by result"}, []string{"result"}),
		SemanticLookup: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "gw_semantic_cache_lookup_seconds", Help: "Time a semantic cache lookup adds to a request",
			Buckets: []float64{.0005, .001, .002, .005, .01, .02, .05, .1, .25, .5, 1, 2}}),
	}
	// Go runtime metrics (goroutines, memory, GC) are needed for the concurrent-stream load test.
	m.Reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	m.Reg.MustRegister(m.Requests, m.Duration, m.TTFT, m.Tokens, m.RateLimited, m.Failover,
		m.UsageDropped, m.IdemReplays, m.CacheHits, m.ProviderUp, m.ProbeLatency, m.ConfigVersion, m.Cost, m.LimiterDegrade,
		m.APIRequests, m.UsageEstimated, m.BalanceFallback, m.SemanticLookups, m.SemanticLookup)
	return m
}

// breakerCollector exports gw_breaker_state. The values are read at scrape time, so they cannot be out of date.
type breakerCollector struct {
	desc   *prometheus.Desc
	states func() map[string]float64
}

// Describe implements prometheus.Collector.
func (c breakerCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

// Collect implements prometheus.Collector.
func (c breakerCollector) Collect(ch chan<- prometheus.Metric) {
	for provider, state := range c.states() {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, state, provider)
	}
}

// ExportBreakerStates adds gw_breaker_state. states returns the state of each provider: 0 closed, 1 open, 2 half-open.
func (m *Metrics) ExportBreakerStates(states func() map[string]float64) {
	m.Reg.MustRegister(breakerCollector{
		desc:   prometheus.NewDesc("gw_breaker_state", "Circuit breaker state: 0 closed, 1 open, 2 half_open", []string{"provider"}, nil),
		states: states,
	})
}

// Handler exposes /metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Reg, promhttp.HandlerOpts{})
}
