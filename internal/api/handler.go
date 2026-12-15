// Package api 实现 OpenAI 兼容的对外接口，并把鉴权、幂等、限流、路由、熔断、转发、记账串成一条请求链路。
package api

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/ssliu1/llm-gateway/internal/auth"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/idempotency"
	"github.com/ssliu1/llm-gateway/internal/observability"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/ratelimit"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/stream"
	"github.com/ssliu1/llm-gateway/internal/usage"
)

// Options 是可调参数，测试里可以改小。
type Options struct {
	MaxBodyBytes     int64
	MaxTokensLimit   int // 单请求 max_tokens 上限
	DefaultMaxTokens int // 客户端没传 max_tokens 时，限流预扣按这个值算
	MaxRetries       int // 首字节前最多重试几次
	RetryBase        time.Duration
	RetryMax         time.Duration
	NonStreamTimeout time.Duration // 非流式请求单次上游调用（含读完响应体）的超时
	IdemCaptureMax   int           // 幂等重放最多保存多大的流式响应
}

func DefaultOptions() Options {
	return Options{
		MaxBodyBytes:     4 << 20,
		MaxTokensLimit:   32768,
		DefaultMaxTokens: 1024,
		MaxRetries:       2,
		RetryBase:        100 * time.Millisecond,
		RetryMax:         2 * time.Second,
		NonStreamTimeout: 120 * time.Second,
		IdemCaptureMax:   1 << 20,
	}
}

// Handler 持有所有依赖。
type Handler struct {
	Cfg      *config.Holder
	Limiter  *ratelimit.Limiter
	Idem     *idempotency.Store // 可为 nil（不启用幂等）
	Usage    *usage.Writer
	Metrics  *observability.Metrics
	Breakers *resilience.Registry
	HTTP     *http.Client
	Opt      Options
}

// Routes 返回对外的路由。
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", h.chat)
	mux.HandleFunc("GET /v1/models", h.models)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.Handle("GET /metrics", h.Metrics.Handler())
	return mux
}

func newRequestID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "req_" + hex.EncodeToString(b)
}

// reqState 汇总一次请求的结果，在 defer 里统一做收尾（结算、记账、指标、幂等），
// 这样无论请求从哪个分支返回，收尾逻辑都不会漏。
type reqState struct {
	id        string
	start     time.Time
	key       *config.APIKey
	alias     string
	limit     ratelimit.Limit
	reserved  int // 限流预扣的 token 数
	reachedUp bool
	status    int
	provider  *config.Provider
	upModel   string
	prompt    int
	completed int
	ttft      time.Duration

	idemKey string
	idemFP  string
	idemRec *idempotency.Record // 非 nil 表示有可重放的成功响应
}

func (h *Handler) chat(w http.ResponseWriter, r *http.Request) {
	st := &reqState{id: newRequestID(), start: time.Now(), status: http.StatusOK}
	w.Header().Set("X-Request-Id", st.id)
	ctx := r.Context()

	// 1. 鉴权（只读内存快照，不访问数据库）
	snap := h.Cfg.Load()
	key, err := auth.Authenticate(snap, r.Header.Get("Authorization"))
	if err != nil {
		code := http.StatusUnauthorized
		if errors.Is(err, auth.ErrDisabled) {
			code = http.StatusForbidden
		}
		writeError(w, code, "authentication_error", "invalid_api_key", err.Error())
		return
	}
	st.key = key

	// 收尾：不管从哪里返回都会执行
	defer h.finish(ctx, st)

	reject := func(status int, typ, code, msg string) {
		st.status = status
		writeError(w, status, typ, code, msg)
	}

	// 读取并解析请求体（限制大小）
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.Opt.MaxBodyBytes))
	if err != nil {
		reject(http.StatusRequestEntityTooLarge, "invalid_request_error", "body_too_large", "请求体过大或读取失败")
		return
	}
	body, err := providers.ParseChatBody(raw)
	if err != nil {
		reject(http.StatusBadRequest, "invalid_request_error", "invalid_json", err.Error())
		return
	}
	st.alias = body.String("model")
	if st.alias == "" {
		reject(http.StatusBadRequest, "invalid_request_error", "missing_model", "缺少 model 字段")
		return
	}
	isStream := body.Bool("stream")
	maxTokens := body.Int("max_tokens")
	if v := body.Int("max_completion_tokens"); v > 0 {
		maxTokens = v
	}
	if maxTokens > h.Opt.MaxTokensLimit {
		reject(http.StatusBadRequest, "invalid_request_error", "max_tokens_too_large",
			fmt.Sprintf("max_tokens 不能超过 %d", h.Opt.MaxTokensLimit))
		return
	}
	if !key.ModelAllowed(st.alias) {
		reject(http.StatusForbidden, "permission_error", "model_not_allowed", "该 API key 无权使用模型 "+st.alias)
		return
	}
	routes := snap.Routes[st.alias]
	if len(routes) == 0 {
		reject(http.StatusNotFound, "invalid_request_error", "model_not_found", "未知模型 "+st.alias)
		return
	}

	// 2. 幂等：Redis 出错时 fail-open（继续处理，靠 usage_events 主键兜底防重复记账）
	if idk := r.Header.Get("Idempotency-Key"); idk != "" && h.Idem != nil {
		fp := idempotency.Fingerprint(raw)
		out, rec, err := h.Idem.Begin(ctx, key.ID, idk, fp)
		switch {
		case err != nil:
			slog.Warn("幂等检查失败，降级为不做幂等", "err", err, "request_id", st.id)
		case out == idempotency.Replay:
			h.Metrics.IdemReplays.Inc()
			w.Header().Set("Idempotent-Replayed", "true")
			w.Header().Set("Content-Type", rec.ContentType)
			w.WriteHeader(rec.Status)
			w.Write(rec.Body)
			st.status = -1 // 重放不产生新用量
			return
		case out == idempotency.InProgress:
			reject(http.StatusConflict, "invalid_request_error", "idempotency_in_progress", "相同 Idempotency-Key 的请求仍在处理中")
			return
		case out == idempotency.Mismatch:
			reject(http.StatusUnprocessableEntity, "invalid_request_error", "idempotency_mismatch", "Idempotency-Key 已被用于内容不同的请求")
			return
		default:
			st.idemKey, st.idemFP = idk, fp
		}
	}

	// 3. 限流：预扣 = 估算输入 token + max_tokens
	if maxTokens == 0 {
		maxTokens = h.Opt.DefaultMaxTokens
	}
	est := len(raw)/4 + maxTokens
	st.limit = ratelimit.Limit{RPM: key.RPM, TPM: key.TPM}
	res := h.Limiter.Allow(ctx, key.ID, st.limit, est)
	if res.Degraded {
		h.Metrics.LimiterDegrade.Inc()
	}
	if !res.Allowed {
		h.Metrics.RateLimited.WithLabelValues(res.Reason).Inc()
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(res.RetryAfter.Seconds()))))
		reject(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_"+res.Reason,
			"超过 "+res.Reason+" 限额，请稍后重试")
		return
	}
	st.reserved = est
	if key.RPM > 0 {
		w.Header().Set("X-RateLimit-Remaining-Requests", strconv.Itoa(res.RPMLeft))
	}
	if key.TPM > 0 {
		w.Header().Set("X-RateLimit-Remaining-Tokens", strconv.Itoa(res.TPMLeft))
	}

	// 4. 调用上游（含熔断、重试、故障切换）
	st.reachedUp = true
	up, fail := h.callUpstream(ctx, snap, routes, body, isStream)
	if fail != nil {
		switch {
		case fail.clientGone:
			st.status = 499 // nginx 的约定：客户端主动断开
		case fail.passthrough != nil:
			st.status = fail.passthrough.status
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fail.passthrough.status)
			w.Write(fail.passthrough.body)
		default:
			reject(fail.status, "upstream_error", fail.code, fail.msg)
		}
		return
	}
	defer up.cancel()
	defer up.resp.Body.Close()
	st.provider, st.upModel = up.prov, up.route.UpstreamModel
	w.Header().Set("X-Gateway-Provider", up.prov.Name)

	if !isStream {
		h.replyNonStream(w, st, up, raw)
		return
	}
	h.replyStream(w, ctx, st, up)
}

// replyNonStream 把已经读完的上游响应写给客户端。
func (h *Handler) replyNonStream(w http.ResponseWriter, st *reqState, up *upstreamOK, raw []byte) {
	var u struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(up.body, &u) == nil {
		st.prompt, st.completed = u.Usage.PromptTokens, u.Usage.CompletionTokens
	}
	st.ttft = time.Since(st.start)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(up.body)
	if st.idemKey != "" {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "application/json", Body: up.body}
	}
}

// replyStream 在"首字节已到"之后转发整条流。
func (h *Handler) replyStream(w http.ResponseWriter, ctx context.Context, st *reqState, up *upstreamOK) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // 告诉 Nginx 不要缓冲 SSE
	w.WriteHeader(http.StatusOK)

	var cp *stream.Capture
	if st.idemKey != "" {
		cp = &stream.Capture{Max: h.Opt.IdemCaptureMax}
	}
	stats := stream.Forward(w, up.reader, st.start, cp)
	st.prompt, st.completed, st.ttft = stats.PromptTokens, stats.CompletionTokens, stats.TTFT

	switch {
	case stats.ClientErr != nil || ctx.Err() != nil:
		st.status = 499
	case stats.UpstreamErr != nil:
		// 首字节之后上游出错：不能重试，只记一次失败并如实记录状态
		st.status = http.StatusBadGateway
		up.br.Record(false)
		h.setBreakerGauge(up.prov, up.br)
	}
	if st.idemKey != "" && st.status == http.StatusOK && cp != nil && !cp.Truncated {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "text/event-stream", Body: append([]byte(nil), cp.Buf.Bytes()...)}
	}
}

// finish 是请求结束时统一执行的收尾。
func (h *Handler) finish(ctx context.Context, st *reqState) {
	if st.status == -1 { // 幂等重放
		return
	}
	// 收尾不能因为客户端已断开（ctx 取消）而跳过，所以用独立的 ctx
	bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if st.reserved > 0 {
		h.Limiter.Settle(bg, st.key.ID, st.limit, st.reserved, st.prompt+st.completed)
	}
	if st.idemKey != "" && h.Idem != nil {
		if st.idemRec != nil {
			if err := h.Idem.Complete(bg, st.key.ID, st.idemKey, st.idemFP, *st.idemRec); err != nil {
				slog.Warn("保存幂等响应失败", "err", err, "request_id", st.id)
			}
		} else {
			h.Idem.Abort(bg, st.key.ID, st.idemKey) // 失败的结果不缓存，允许客户端用同一个 key 重试
		}
	}
	if !st.reachedUp {
		return
	}
	latency := time.Since(st.start)
	provName, provID := "none", int64(0)
	if st.provider != nil {
		provName, provID = st.provider.Name, st.provider.ID
	}
	h.Metrics.Requests.WithLabelValues(st.alias, provName, strconv.Itoa(st.status)).Inc()
	h.Metrics.Duration.WithLabelValues(st.alias).Observe(latency.Seconds())
	if st.ttft > 0 {
		h.Metrics.TTFT.WithLabelValues(st.alias).Observe(st.ttft.Seconds())
	}
	h.Metrics.Tokens.WithLabelValues(st.alias, "prompt").Add(float64(st.prompt))
	h.Metrics.Tokens.WithLabelValues(st.alias, "completion").Add(float64(st.completed))
	h.Usage.Record(usage.Event{
		RequestID: st.id, KeyID: st.key.ID, ProjectID: st.key.ProjectID, OrgID: st.key.OrgID,
		ModelAlias: st.alias, ProviderID: provID, UpstreamModel: st.upModel,
		PromptTokens: st.prompt, CompletionTokens: st.completed,
		LatencyMs: int(latency.Milliseconds()), TTFTMs: int(st.ttft.Milliseconds()), Status: st.status,
	})
}

// ---- 上游调用：熔断 + 重试 + 故障切换 ----

type upstreamOK struct {
	prov   *config.Provider
	route  config.Route
	br     *resilience.Breaker
	resp   *http.Response
	reader *bufio.Reader // 流式：已经 Peek 过首字节
	body   []byte        // 非流式：已读完的响应体
	cancel context.CancelFunc
}

type upstreamFail struct {
	clientGone  bool
	status      int
	code, msg   string
	passthrough *struct {
		status int
		body   []byte
	} // 上游返回 4xx：原样转给客户端
}

func (h *Handler) setBreakerGauge(p *config.Provider, br *resilience.Breaker) {
	h.Metrics.BreakerState.WithLabelValues(p.Name).Set(float64(br.State()))
}

// pick 按优先级选第一个熔断器放行的路由；本次请求已经失败过的路由先跳过，实在没有再回头重试它们。
func (h *Handler) pick(routes []config.Route, failed []bool) (int, *resilience.Breaker) {
	for pass := 0; pass < 2; pass++ {
		for i, rt := range routes {
			if pass == 0 && failed[i] {
				continue
			}
			if br := h.Breakers.Get(rt.ProviderID); br.Allow() {
				return i, br
			}
		}
	}
	return -1, nil
}

// callUpstream 的规则：
//   - 失败 = 连接错误、超时、5xx、429（计入熔断器）；其他 4xx 是调用方的错，原样返回，不计失败。
//   - 重试和切换只发生在"客户端还没收到任何字节"之前：流式请求用 Peek 确认拿到首字节才算成功，
//     非流式请求把响应体完整读完才算成功。
//   - 退避期间监听 ctx，客户端断开立刻停止。
func (h *Handler) callUpstream(ctx context.Context, snap *config.Snapshot, routes []config.Route, body providers.ChatBody, isStream bool) (*upstreamOK, *upstreamFail) {
	failed := make([]bool, len(routes))
	lastMsg := ""
	for attempt := 0; attempt <= h.Opt.MaxRetries; attempt++ {
		if attempt > 0 {
			if err := resilience.Sleep(ctx, resilience.Backoff(attempt-1, h.Opt.RetryBase, h.Opt.RetryMax)); err != nil {
				return nil, &upstreamFail{clientGone: true}
			}
		}
		idx, br := h.pick(routes, failed)
		if idx < 0 {
			break // 所有供应商都在熔断
		}
		rt := routes[idx]
		prov := snap.Providers[rt.ProviderID]

		reqCtx, cancel := ctx, context.CancelFunc(func() {})
		if !isStream {
			reqCtx, cancel = context.WithTimeout(ctx, h.Opt.NonStreamTimeout)
		}
		ok, fail, retryable := h.tryOnce(reqCtx, cancel, prov, rt, br, body, isStream)
		if ok != nil {
			return ok, nil
		}
		cancel()
		if ctx.Err() != nil {
			br.Release()
			return nil, &upstreamFail{clientGone: true}
		}
		if !retryable {
			return nil, fail
		}
		failed[idx] = true
		lastMsg = fail.msg
		h.Metrics.Failover.WithLabelValues(prov.Name).Inc()
	}
	if lastMsg == "" {
		return nil, &upstreamFail{status: http.StatusServiceUnavailable, code: "no_available_provider", msg: "所有上游供应商当前都不可用（熔断中）"}
	}
	return nil, &upstreamFail{status: http.StatusBadGateway, code: "upstream_failed", msg: "上游调用失败: " + lastMsg}
}

// tryOnce 做一次上游尝试。返回 (成功结果, 失败信息, 是否可以重试)。
func (h *Handler) tryOnce(ctx context.Context, cancel context.CancelFunc, prov *config.Provider, rt config.Route,
	br *resilience.Breaker, body providers.ChatBody, isStream bool) (*upstreamOK, *upstreamFail, bool) {

	markFail := func(msg string) (*upstreamOK, *upstreamFail, bool) {
		if ctx.Err() == nil { // 客户端取消不算供应商的错
			br.Record(false)
		}
		h.setBreakerGauge(prov, br)
		return nil, &upstreamFail{msg: msg}, true
	}

	resp, err := providers.OpenAIChat(ctx, h.HTTP, prov, rt.UpstreamModel, body)
	if err != nil {
		return markFail(err.Error())
	}
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return markFail("上游返回 " + strconv.Itoa(resp.StatusCode))
	}
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		br.Record(true) // 4xx 说明供应商是活的，是请求本身有问题
		h.setBreakerGauge(prov, br)
		return nil, &upstreamFail{passthrough: &struct {
			status int
			body   []byte
		}{resp.StatusCode, b}}, false
	}

	ok := &upstreamOK{prov: prov, route: rt, br: br, resp: resp, cancel: cancel}
	if isStream {
		ok.reader = bufio.NewReaderSize(resp.Body, 64<<10)
		if _, err := ok.reader.Peek(1); err != nil { // 等首字节：拿不到说明还没开始输出，仍可重试
			resp.Body.Close()
			return markFail("等待首字节失败: " + err.Error())
		}
	} else {
		b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			resp.Body.Close()
			return markFail("读取上游响应失败: " + err.Error())
		}
		ok.body = b
	}
	br.Record(true)
	h.setBreakerGauge(prov, br)
	return ok, nil, false
}

// ---- /v1/models ----

func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	snap := h.Cfg.Load()
	key, err := auth.Authenticate(snap, r.Header.Get("Authorization"))
	if err != nil {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", err.Error())
		return
	}
	var aliases []string
	for a := range snap.Routes {
		if key.ModelAllowed(a) {
			aliases = append(aliases, a)
		}
	}
	sort.Strings(aliases)
	data := make([]map[string]any, 0, len(aliases))
	for _, a := range aliases {
		data = append(data, map[string]any{"id": a, "object": "model", "owned_by": "gateway"})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}
