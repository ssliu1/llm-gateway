// Package api implements the OpenAI-compatible public API and chains auth, idempotency, rate limiting, routing, circuit breaking, forwarding and accounting into one request pipeline.
package api

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/ssliu1/llm-gateway/internal/auth"
	"github.com/ssliu1/llm-gateway/internal/billing"
	"github.com/ssliu1/llm-gateway/internal/budget"
	"github.com/ssliu1/llm-gateway/internal/cache"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/idempotency"
	"github.com/ssliu1/llm-gateway/internal/observability"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/ratelimit"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/routing"
	"github.com/ssliu1/llm-gateway/internal/stream"
	"github.com/ssliu1/llm-gateway/internal/tracing"
	"github.com/ssliu1/llm-gateway/internal/usage"
)

// Options are tunable parameters; tests can shrink them.
type Options struct {
	MaxBodyBytes     int64
	MaxTokensLimit   int // per-request max_tokens limit
	DefaultMaxTokens int // value used for the rate-limit reservation when the client sends no max_tokens
	MaxRetries       int // maximum retries before the first byte
	RetryBase        time.Duration
	RetryMax         time.Duration
	NonStreamTimeout time.Duration // timeout of one upstream call of a non-streaming request (including reading the whole body)
	IdemCaptureMax   int           // maximum size of a streaming response saved for idempotent replay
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

// Handler holds all dependencies.
type Handler struct {
	Cfg      *config.Holder
	Limiter  *ratelimit.Limiter
	Sem      *ratelimit.Semaphore // may be nil (no concurrency limit)
	Idem     *idempotency.Store   // may be nil (idempotency disabled)
	Billing  *billing.Service     // may be nil (billing disabled: no balance check, no cost)
	Budget   *budget.Store        // may be nil (budgets not enforced)
	Cache    *cache.Store         // may be nil (no response cache)
	Usage    *usage.Writer
	Metrics  *observability.Metrics
	Breakers *resilience.Registry
	HTTP     *http.Client
	Opt      Options
}

// Routes returns the public routes.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", h.proxy(epChat))
	mux.HandleFunc("POST /v1/embeddings", h.proxy(epEmbeddings))
	mux.HandleFunc("POST /v1/rerank", h.proxy(epRerank))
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

// endpoint describes one proxied API. All of them share the same pipeline and differ only in these details.
type endpoint struct {
	kind   string // "chat", "embeddings" or "rerank"
	path   string // upstream path
	stream bool   // whether the request may ask for streaming
}

var (
	epChat       = endpoint{kind: "chat", path: "/v1/chat/completions", stream: true}
	epEmbeddings = endpoint{kind: "embeddings", path: "/v1/embeddings"}
	epRerank     = endpoint{kind: "rerank", path: "/v1/rerank"}
)

// reqState collects the outcome of one request; the deferred finish step uses it for settlement, accounting, metrics and idempotency,
// so no return branch can forget the wrap-up logic.
type reqState struct {
	id        string
	log       *slog.Logger // carries request_id (and trace_id when tracing is on)
	span      trace.Span
	start     time.Time
	key       *config.APIKey
	alias     string
	limit     ratelimit.Limit
	reserved  int // tokens pre-deducted from the rate limiter
	slot      *ratelimit.Slot
	reachedUp bool
	status    int
	provider  *config.Provider
	upModel   string
	prompt    int
	completed int
	ttft      time.Duration

	estInput  int   // estimated input tokens
	frozen    int64 // amount reserved from the org balance (0 = nothing reserved)
	price     billing.Price
	cached    bool   // served from the response cache
	cacheKey  string // set when a fresh successful response should be written to the cache
	cacheBody []byte
	cost      int64 // amount actually charged

	idemKey string
	idemFP  string
	idemRec *idempotency.Record // non-nil means there is a successful response that can be replayed
}

// proxy returns the HTTP handler of one endpoint. The pipeline is:
// auth -> parse -> idempotency -> rate limit -> budget -> cache -> route -> reserve balance -> upstream -> settle.
func (h *Handler) proxy(ep endpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h.serve(ep, w, r) }
}

func (h *Handler) serve(ep endpoint, w http.ResponseWriter, r *http.Request) {
	st := &reqState{id: newRequestID(), start: time.Now(), status: http.StatusOK}
	w.Header().Set("X-Request-Id", st.id)

	// Tracing: continue the caller's trace if it sent a W3C traceparent header, otherwise start a new one.
	ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, st.span = tracing.Tracer().Start(ctx, "gateway.request", trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("request_id", st.id), attribute.String("http.path", ep.path)))
	defer st.span.End() // registered first, so it runs last: after finish has put the outcome on the span
	st.log = slog.With("request_id", st.id)
	if sc := st.span.SpanContext(); sc.IsValid() {
		st.log = st.log.With("trace_id", sc.TraceID().String())
		w.Header().Set("X-Trace-Id", sc.TraceID().String())
	}

	// 1. Authentication (reads only the in-memory snapshot, no database access)
	snap := h.Cfg.Load()
	key, err := auth.Authenticate(snap, r.Header.Get("Authorization"))
	if err != nil {
		code := http.StatusUnauthorized
		if errors.Is(err, auth.ErrDisabled) {
			code = http.StatusForbidden
		}
		st.span.SetAttributes(attribute.Int("http.status_code", code))
		st.span.SetStatus(codes.Error, "authentication failed")
		writeError(w, code, "authentication_error", "invalid_api_key", err.Error())
		return
	}
	st.key = key
	st.span.SetAttributes(attribute.Int64("org.id", key.OrgID), attribute.Int64("key.id", key.ID))

	// Wrap-up: runs no matter where the function returns
	defer h.finish(ctx, st)

	reject := func(status int, typ, code, msg string) {
		st.status = status
		writeError(w, status, typ, code, msg)
	}

	// Read and parse the request body (size limited)
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.Opt.MaxBodyBytes))
	if err != nil {
		reject(http.StatusRequestEntityTooLarge, "invalid_request_error", "body_too_large", "request body too large or unreadable")
		return
	}
	body, err := providers.ParseChatBody(raw)
	if err != nil {
		reject(http.StatusBadRequest, "invalid_request_error", "invalid_json", err.Error())
		return
	}
	st.alias = body.String("model")
	if st.alias == "" {
		reject(http.StatusBadRequest, "invalid_request_error", "missing_model", "missing model field")
		return
	}
	isStream := ep.stream && body.Bool("stream")
	maxTokens := 0 // output tokens we must budget for; only chat generates a variable amount
	if ep.kind == "chat" {
		maxTokens = body.Int("max_tokens")
		if v := body.Int("max_completion_tokens"); v > 0 {
			maxTokens = v
		}
		if maxTokens > h.Opt.MaxTokensLimit {
			reject(http.StatusBadRequest, "invalid_request_error", "max_tokens_too_large",
				fmt.Sprintf("max_tokens must not exceed %d", h.Opt.MaxTokensLimit))
			return
		}
		if maxTokens == 0 {
			maxTokens = h.Opt.DefaultMaxTokens
		}
	}
	if !key.ModelAllowed(st.alias) {
		reject(http.StatusForbidden, "permission_error", "model_not_allowed", "this API key may not use model "+st.alias)
		return
	}
	// Routes are ordered per request: priority groups first, weighted random inside a group.
	routes := routing.Order(snap.Routes[st.alias], nil)
	if len(routes) == 0 {
		reject(http.StatusNotFound, "invalid_request_error", "model_not_found", "unknown model "+st.alias)
		return
	}
	st.estInput = len(raw) / 4

	// 2. Idempotency: fail-open when Redis errors (keep going; the usage_events primary key still prevents double accounting)
	if idk := r.Header.Get("Idempotency-Key"); idk != "" && h.Idem != nil {
		fp := idempotency.Fingerprint(raw)
		out, rec, err := h.Idem.Begin(ctx, key.ID, idk, fp)
		switch {
		case err != nil:
			st.log.Warn("idempotency check failed, continuing without idempotency", "err", err)
		case out == idempotency.Replay:
			h.Metrics.IdemReplays.Inc()
			w.Header().Set("Idempotent-Replayed", "true")
			w.Header().Set("Content-Type", rec.ContentType)
			w.WriteHeader(rec.Status)
			w.Write(rec.Body)
			st.status = -1 // a replay produces no new usage
			return
		case out == idempotency.InProgress:
			reject(http.StatusConflict, "invalid_request_error", "idempotency_in_progress", "a request with the same Idempotency-Key is still being processed")
			return
		case out == idempotency.Mismatch:
			reject(http.StatusUnprocessableEntity, "invalid_request_error", "idempotency_mismatch", "Idempotency-Key was already used with a different request body")
			return
		default:
			st.idemKey, st.idemFP = idk, fp
		}
	}

	// 3. Rate limiting: reservation = estimated input tokens + max output tokens
	est := st.estInput + maxTokens
	st.limit = ratelimit.Limit{RPM: key.RPM, TPM: key.TPM}
	_, rlSpan := tracing.Tracer().Start(ctx, "ratelimit")
	res := h.Limiter.Allow(ctx, key.ID, st.limit, est)
	rlSpan.SetAttributes(attribute.Bool("allowed", res.Allowed), attribute.Bool("degraded", res.Degraded))
	rlSpan.End()
	if res.Degraded {
		h.Metrics.LimiterDegrade.Inc()
	}
	if !res.Allowed {
		h.Metrics.RateLimited.WithLabelValues(res.Reason).Inc()
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(res.RetryAfter.Seconds()))))
		reject(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_"+res.Reason,
			"exceeded the "+res.Reason+" limit, please retry later")
		return
	}
	st.reserved = est
	if key.RPM > 0 {
		w.Header().Set("X-RateLimit-Remaining-Requests", strconv.Itoa(res.RPMLeft))
	}
	if key.TPM > 0 {
		w.Header().Set("X-RateLimit-Remaining-Tokens", strconv.Itoa(res.TPMLeft))
	}

	// Concurrency: streams can last long, so RPM alone cannot bound how many requests are in flight.
	if h.Sem != nil && key.MaxConcurrency > 0 {
		slot, ok, degraded := h.Sem.Acquire(ctx, key.ID, key.MaxConcurrency)
		if degraded {
			h.Metrics.LimiterDegrade.Inc()
		}
		if !ok {
			h.Metrics.RateLimited.WithLabelValues("concurrency").Inc()
			w.Header().Set("Retry-After", "1")
			reject(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_concurrency",
				fmt.Sprintf("too many concurrent requests (limit %d)", key.MaxConcurrency))
			return
		}
		st.slot = slot
	}

	// 4. Budget (soft limit, per key). Redis errors fail open.
	if h.Budget != nil {
		which, err := h.Budget.Exceeded(ctx, key.ID, key.DailyBudgetMicros, key.MonthlyBudgetMicros, time.Now())
		if err != nil {
			st.log.Warn("budget check failed, continuing", "err", err)
		} else if which != "" {
			h.Metrics.RateLimited.WithLabelValues("budget_" + which).Inc()
			reject(http.StatusTooManyRequests, "budget_error", "budget_"+which+"_exceeded",
				"the "+which+" budget of this API key is used up")
			return
		}
	}

	// 5. Cache: a hit needs no reservation and no upstream call. (The design doc checks the cache after the
	// reservation; looking first avoids two MySQL writes for every hit, see docs/开发过程.md.)
	if h.Cache != nil && cacheable(ep, body, isStream) {
		if ck, err := cache.Key(key.OrgID, ep.kind, st.alias, body); err == nil {
			_, cSpan := tracing.Tracer().Start(ctx, "cache.lookup")
			hit, ok := h.Cache.Get(ctx, ck)
			cSpan.SetAttributes(attribute.Bool("hit", ok))
			cSpan.End()
			if ok {
				h.replyCached(w, st, hit)
				return
			}
			st.cacheKey = ck
		}
	}

	// 6. Reserve balance: the worst case over all candidate routes (we do not know yet which one will be used).
	var maxCost int64
	for _, rt := range routes {
		if c := snap.Prices[config.PriceKey{ProviderID: rt.ProviderID, UpstreamModel: rt.UpstreamModel}].Cost(st.estInput, maxTokens); c > maxCost {
			maxCost = c
		}
	}
	if h.Billing != nil && maxCost > 0 {
		_, bSpan := tracing.Tracer().Start(ctx, "billing.freeze", trace.WithAttributes(attribute.Int64("amount_micros", maxCost)))
		balance, err := h.Billing.Freeze(ctx, key.OrgID, st.id, maxCost)
		if err != nil && !errors.Is(err, billing.ErrInsufficient) {
			bSpan.RecordError(err)
		}
		bSpan.End()
		switch {
		case errors.Is(err, billing.ErrInsufficient):
			h.Metrics.RateLimited.WithLabelValues("balance").Inc()
			reject(http.StatusPaymentRequired, "billing_error", "insufficient_balance", "insufficient balance")
			return
		case err != nil:
			// Money is involved, so fail closed: never serve a request we could not reserve for.
			st.log.Error("balance reservation failed", "err", err)
			reject(http.StatusServiceUnavailable, "billing_error", "billing_unavailable", "billing is temporarily unavailable")
			return
		}
		st.frozen = maxCost
		w.Header().Set("X-Balance-Remaining-Micros", strconv.FormatInt(balance, 10))
	}

	// 7. Call upstream (circuit breaking, retry, failover)
	st.reachedUp = true
	up, fail := h.callUpstream(ctx, snap, ep.path, routes, body, isStream)
	if fail != nil {
		switch {
		case fail.clientGone:
			st.status = 499 // nginx convention: client closed the connection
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
	st.price = snap.Prices[config.PriceKey{ProviderID: up.prov.ID, UpstreamModel: up.route.UpstreamModel}]
	w.Header().Set("X-Gateway-Provider", up.prov.Name)

	if !isStream {
		h.replyNonStream(w, st, up)
		return
	}
	h.replyStream(w, ctx, st, up)
}

// cacheable says whether a request may be served from / written to the exact-match cache:
// every embeddings request (same text, same vector), and non-streaming chat requests with temperature explicitly 0
// (deterministic enough that replaying the previous answer is what the caller asked for).
func cacheable(ep endpoint, body providers.ChatBody, isStream bool) bool {
	switch ep.kind {
	case "embeddings":
		return true
	case "chat":
		raw, ok := body["temperature"]
		if !ok || isStream {
			return false
		}
		var t float64
		return json.Unmarshal(raw, &t) == nil && t == 0
	}
	return false
}

// usageOf extracts token usage from an OpenAI-style (chat, embeddings) or rerank-style response body.
func usageOf(body []byte) (prompt, completion int) {
	var u struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &u) != nil {
		return 0, 0
	}
	prompt, completion = u.Usage.PromptTokens, u.Usage.CompletionTokens
	if prompt == 0 && u.Usage.TotalTokens > completion { // rerank only reports total_tokens
		prompt = u.Usage.TotalTokens - completion
	}
	return prompt, completion
}

// replyCached answers from the cache: no upstream call, no charge.
func (h *Handler) replyCached(w http.ResponseWriter, st *reqState, body []byte) {
	st.cached, st.reachedUp = true, true
	st.prompt, st.completed = usageOf(body)
	st.ttft = time.Since(st.start)
	h.Metrics.CacheHits.Inc()
	w.Header().Set("X-Cache", "HIT")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
	if st.idemKey != "" {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "application/json", Body: body}
	}
}

// replyNonStream writes the fully read upstream response to the client.
func (h *Handler) replyNonStream(w http.ResponseWriter, st *reqState, up *upstreamOK) {
	st.prompt, st.completed = usageOf(up.body)
	st.ttft = time.Since(st.start)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(up.body)
	if st.cacheKey != "" {
		st.cacheBody = up.body
	}
	if st.idemKey != "" {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "application/json", Body: up.body}
	}
}

// replyStream forwards the whole stream after the first byte has arrived.
func (h *Handler) replyStream(w http.ResponseWriter, ctx context.Context, st *reqState, up *upstreamOK) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // tell Nginx not to buffer SSE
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
		// upstream failed after the first byte: no retry; record one failure and log the real status
		st.status = http.StatusBadGateway
		up.br.Record(false)
		h.setBreakerGauge(up.prov, up.br)
	}
	if st.idemKey != "" && st.status == http.StatusOK && cp != nil && !cp.Truncated {
		st.idemRec = &idempotency.Record{Status: 200, ContentType: "text/event-stream", Body: append([]byte(nil), cp.Buf.Bytes()...)}
	}
}

// finish is the common wrap-up run when a request ends: settle the limiter and the balance, record budget,
// cache, idempotency, metrics and the usage event.
func (h *Handler) finish(ctx context.Context, st *reqState) {
	if st.status == -1 { // idempotent replay
		return
	}
	// Wrap-up must not be skipped because the client disconnected (ctx cancelled), so use an independent ctx
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Put the outcome on the request span (the span itself is ended by serve after this function returns).
	defer func() {
		st.span.SetAttributes(
			attribute.Int("http.status_code", st.status), attribute.String("model", st.alias),
			attribute.Bool("cached", st.cached), attribute.Int("tokens.prompt", st.prompt), attribute.Int("tokens.completion", st.completed),
			attribute.Int64("cost_micros", st.cost), attribute.Int64("ttft_ms", st.ttft.Milliseconds()))
		if st.provider != nil {
			st.span.SetAttributes(attribute.String("provider", st.provider.Name))
		}
		if st.status >= 500 {
			st.span.SetStatus(codes.Error, "request failed")
		}
	}()

	// Token accounting. If the stream was cut before upstream reported usage, charge at least the estimated input.
	prompt, completed := st.prompt, st.completed
	if prompt == 0 && st.provider != nil && !st.cached && (st.status == 499 || st.status == http.StatusBadGateway) {
		prompt = st.estInput
	}

	st.slot.Release(bg) // nil-safe

	if st.reserved > 0 {
		actual := prompt + completed
		if st.cached {
			actual = 0 // nothing was consumed upstream: give the whole reservation back
		}
		h.Limiter.Settle(bg, st.key.ID, st.limit, st.reserved, actual)
	}

	// Money: charge the real cost and return the rest of the reservation. A request that never reached a
	// provider (or failed with no tokens) releases the whole reservation.
	if st.frozen > 0 && h.Billing != nil {
		var cost int64
		if st.provider != nil {
			cost = st.price.Cost(prompt, completed)
		}
		var err error
		_, sSpan := tracing.Tracer().Start(trace.ContextWithSpan(bg, st.span), "billing.settle", trace.WithAttributes(attribute.Int64("cost_micros", cost)))
		if cost == 0 {
			err = h.Billing.Release(bg, st.key.OrgID, st.id)
		} else {
			st.cost, err = h.Billing.Settle(bg, st.key.OrgID, st.id, cost)
		}
		sSpan.End()
		if err != nil {
			// The reconciler will return the reservation later, so the customer is not overcharged.
			st.log.Error("balance settlement failed", "err", err)
		}
	}
	if st.cost > 0 {
		h.Metrics.Cost.WithLabelValues(st.alias).Add(float64(st.cost))
		if h.Budget != nil {
			if err := h.Budget.Add(bg, st.key.ID, st.cost, time.Now()); err != nil {
				st.log.Warn("recording budget spend failed", "err", err)
			}
		}
	}

	if st.cacheBody != nil && h.Cache != nil && st.status == http.StatusOK {
		if err := h.Cache.Set(bg, st.cacheKey, st.cacheBody); err != nil {
			st.log.Warn("writing cache failed", "err", err)
		}
	}
	if st.idemKey != "" && h.Idem != nil {
		if st.idemRec != nil {
			if err := h.Idem.Complete(bg, st.key.ID, st.idemKey, st.idemFP, *st.idemRec); err != nil {
				st.log.Warn("failed to save idempotent response", "err", err)
			}
		} else {
			h.Idem.Abort(bg, st.key.ID, st.idemKey) // failed results are not cached, so the client may retry with the same key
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
	if st.cached {
		provName = "cache"
	}
	h.Metrics.Requests.WithLabelValues(st.alias, provName, strconv.Itoa(st.status)).Inc()
	h.Metrics.Duration.WithLabelValues(st.alias).Observe(latency.Seconds())
	if st.ttft > 0 {
		h.Metrics.TTFT.WithLabelValues(st.alias).Observe(st.ttft.Seconds())
	}
	h.Metrics.Tokens.WithLabelValues(st.alias, "prompt").Add(float64(prompt))
	h.Metrics.Tokens.WithLabelValues(st.alias, "completion").Add(float64(completed))
	h.Usage.Record(usage.Event{
		RequestID: st.id, KeyID: st.key.ID, ProjectID: st.key.ProjectID, OrgID: st.key.OrgID,
		ModelAlias: st.alias, ProviderID: provID, UpstreamModel: st.upModel,
		PromptTokens: prompt, CompletionTokens: completed, CostMicros: st.cost, Cached: st.cached,
		LatencyMs: int(latency.Milliseconds()), TTFTMs: int(st.ttft.Milliseconds()), Status: st.status,
	})
}

// ---- Upstream calls: circuit breaking + retry + failover ----

type upstreamOK struct {
	prov   *config.Provider
	route  config.Route
	br     *resilience.Breaker
	resp   *http.Response
	reader *bufio.Reader // streaming: the first byte has already been peeked
	body   []byte        // non-streaming: the response body, already fully read
	cancel context.CancelFunc
}

type upstreamFail struct {
	clientGone  bool
	status      int
	code, msg   string
	passthrough *struct {
		status int
		body   []byte
	} // upstream returned 4xx: pass it through to the client unchanged
}

func (h *Handler) setBreakerGauge(p *config.Provider, br *resilience.Breaker) {
	h.Metrics.BreakerState.WithLabelValues(p.Name).Set(float64(br.State()))
}

// pick selects the first route whose breaker allows a request; routes that already failed for this request are skipped first and only retried when nothing else is left.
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

// Rules of callUpstream:
//   - Failure = connection error, timeout, 5xx, 429 (counted by the breaker); other 4xx are the caller's fault, returned as is and not counted.
//   - Retry and failover only happen before "the client has received any byte": a streaming request counts as successful only once Peek got the first byte,
//     a non-streaming request only once the body has been read completely.
//   - Backoff listens to ctx and stops immediately when the client disconnects.
func (h *Handler) callUpstream(ctx context.Context, snap *config.Snapshot, path string, routes []config.Route, body providers.ChatBody, isStream bool) (*upstreamOK, *upstreamFail) {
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
			break // every provider is circuit-broken
		}
		rt := routes[idx]
		prov := snap.Providers[rt.ProviderID]

		reqCtx, cancel := ctx, context.CancelFunc(func() {})
		if !isStream {
			reqCtx, cancel = context.WithTimeout(ctx, h.Opt.NonStreamTimeout)
		}
		ok, fail, retryable := h.tryOnce(reqCtx, cancel, path, prov, rt, br, body, isStream)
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
		return nil, &upstreamFail{status: http.StatusServiceUnavailable, code: "no_available_provider", msg: "all upstream providers are currently unavailable (circuit open)"}
	}
	return nil, &upstreamFail{status: http.StatusBadGateway, code: "upstream_failed", msg: "upstream call failed: " + lastMsg}
}

// tryOnce makes one upstream attempt. It returns (success result, failure info, whether it may be retried).
func (h *Handler) tryOnce(ctx context.Context, cancel context.CancelFunc, path string, prov *config.Provider, rt config.Route,
	br *resilience.Breaker, body providers.ChatBody, isStream bool) (*upstreamOK, *upstreamFail, bool) {

	markFail := func(msg string) (*upstreamOK, *upstreamFail, bool) {
		if ctx.Err() == nil { // a client cancellation is not the provider's fault
			br.Record(false)
		}
		h.setBreakerGauge(prov, br)
		return nil, &upstreamFail{msg: msg}, true
	}

	// One span per upstream attempt (retries and failover each get their own). For streams it ends at the first byte.
	ctx, span := tracing.Tracer().Start(ctx, "upstream.attempt", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("provider", prov.Name), attribute.String("upstream_model", rt.UpstreamModel), attribute.Bool("stream", isStream)))
	defer span.End()

	resp, err := providers.Do(ctx, h.HTTP, prov, path, rt.UpstreamModel, body)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "upstream call failed")
		return markFail(err.Error())
	}
	span.SetAttributes(attribute.Int("http.status_code", resp.StatusCode))
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		span.SetStatus(codes.Error, "upstream returned "+strconv.Itoa(resp.StatusCode))
		return markFail("upstream returned " + strconv.Itoa(resp.StatusCode))
	}
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		br.Record(true) // 4xx means the provider is alive; the request itself is at fault
		h.setBreakerGauge(prov, br)
		return nil, &upstreamFail{passthrough: &struct {
			status int
			body   []byte
		}{resp.StatusCode, b}}, false
	}

	ok := &upstreamOK{prov: prov, route: rt, br: br, resp: resp, cancel: cancel}
	if isStream {
		ok.reader = bufio.NewReaderSize(resp.Body, 64<<10)
		if _, err := ok.reader.Peek(1); err != nil { // wait for the first byte: if it never comes nothing was output yet, so retry is still possible
			resp.Body.Close()
			return markFail("waiting for first byte failed: " + err.Error())
		}
	} else {
		b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			resp.Body.Close()
			return markFail("reading upstream response failed: " + err.Error())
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
