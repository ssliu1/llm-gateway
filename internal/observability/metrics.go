// Package observability 提供 Prometheus 指标和日志。
package observability

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"net/http"
)

// Metrics 集中定义所有指标，使用独立的 Registry，测试里可以随便新建而不会重复注册 panic。
type Metrics struct {
	Reg            *prometheus.Registry
	Requests       *prometheus.CounterVec   // model, provider, status
	Duration       *prometheus.HistogramVec // model
	TTFT           *prometheus.HistogramVec // model
	Tokens         *prometheus.CounterVec   // model, type(prompt|completion)
	RateLimited    *prometheus.CounterVec   // reason(rpm|tpm|concurrency)
	Failover       *prometheus.CounterVec   // from_provider
	BreakerState   *prometheus.GaugeVec     // provider: 0 closed 1 open 2 half_open
	UsageDropped   prometheus.Counter
	IdemReplays    prometheus.Counter
	LimiterDegrade prometheus.Counter // Redis 不可用，走本地兜底限流的次数
}

func NewMetrics() *Metrics {
	m := &Metrics{
		Reg: prometheus.NewRegistry(),
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_requests_total", Help: "网关处理的请求数"}, []string{"model", "provider", "status"}),
		Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gw_request_duration_seconds", Help: "请求总耗时",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}}, []string{"model"}),
		TTFT: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gw_ttft_seconds", Help: "流式请求首字节时间",
			Buckets: []float64{.01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}}, []string{"model"}),
		Tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_tokens_total", Help: "token 数"}, []string{"model", "type"}),
		RateLimited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_ratelimit_rejected_total", Help: "限流拒绝数"}, []string{"reason"}),
		Failover: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gw_failover_total", Help: "故障切换/重试次数"}, []string{"from_provider"}),
		BreakerState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gw_breaker_state", Help: "熔断器状态：0 closed 1 open 2 half_open"}, []string{"provider"}),
		UsageDropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gw_usage_events_dropped_total", Help: "因队列满而丢弃的用量事件数"}),
		IdemReplays: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gw_idempotent_replays_total", Help: "幂等重放次数"}),
		LimiterDegrade: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gw_ratelimit_degraded_total", Help: "Redis 不可用，使用本地兜底限流的次数"}),
	}
	// Go runtime metrics (goroutines, memory, GC) are needed for the concurrent-stream load test.
	m.Reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	m.Reg.MustRegister(m.Requests, m.Duration, m.TTFT, m.Tokens, m.RateLimited, m.Failover,
		m.BreakerState, m.UsageDropped, m.IdemReplays, m.LimiterDegrade)
	return m
}

// Handler 暴露 /metrics。
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Reg, promhttp.HandlerOpts{})
}
