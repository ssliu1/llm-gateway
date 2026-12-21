// Package api implements the OpenAI-compatible public API. It chains authentication, idempotency,
// rate limiting, budgets, caching, routing, circuit breaking, forwarding and accounting into one request pipeline.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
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

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/ssliu1/llm-gateway/internal/auth"
	"github.com/ssliu1/llm-gateway/internal/billing"
	"github.com/ssliu1/llm-gateway/internal/budget"
	"github.com/ssliu1/llm-gateway/internal/cache"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/idempotency"
	"github.com/ssliu1/llm-gateway/internal/livefeed"
	"github.com/ssliu1/llm-gateway/internal/observability"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/ratelimit"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/routing"
	"github.com/ssliu1/llm-gateway/internal/tracing"
	"github.com/ssliu1/llm-gateway/internal/usage"
)

// Options are tunable parameters; tests can shrink them.
type Options struct {
	MaxBodyBytes     int64
	MaxTokensLimit   int // per-request max_tokens limit
	DefaultMaxTokens int // output limit of a chat request that sets none: reserved for, and sent to the provider
	MaxRetries       int // maximum retries before the first byte
	RetryBase        time.Duration
	RetryMax         time.Duration
	NonStreamTimeout time.Duration // timeout of one upstream call of a non-streaming request (including reading the whole body)
	IdemCaptureMax   int           // maximum size of a streaming response saved for idempotent replay

	// StreamMaxDuration is the longest a streaming request may run, from arrival to the last byte. A stream still
	// running then is ended with an error event. It exists for billing: see StaleAfter.
	StreamMaxDuration time.Duration
	// FirstByteTimeout is how long a streaming attempt may wait for the first byte after the upstream's response
	// headers. Expiry is an upstream failure (counted by the breaker), and the request is retried or failed over:
	// nothing has been sent to the client yet. Waiting for the headers is bounded by the HTTP client.
	FirstByteTimeout time.Duration
	// StreamIdleTimeout is the longest gap allowed between two lines of a stream after the first byte. Expiry ends
	// the stream with an error event and counts as an upstream failure.
	StreamIdleTimeout time.Duration
	// ClientWriteTimeout bounds writing the response to the client: all of it must be written by arrival + the
	// request's own limit (StreamMaxDuration for a stream, the longest non-streaming request otherwise) + this.
	// A client that keeps the connection open but stops reading blocks every write (back-pressure); the deadline
	// makes that write fail, so the request ends and is settled well before StaleAfter. Without it such a client
	// could hold a request, and its balance reservation, past the reconciler threshold (issue #35). 0 = no limit.
	ClientWriteTimeout time.Duration

	// SemanticEmbedModel is the model alias used to embed questions for the semantic cache (Handler.Semantic).
	SemanticEmbedModel string
	// SemanticEmbedTimeout bounds the embedding call of one lookup, retries included. When it runs out the lookup
	// counts as a miss: the semantic cache may only save time, never add much.
	SemanticEmbedTimeout time.Duration
}

// DefaultOptions returns the production defaults.
func DefaultOptions() Options {
	return Options{
		MaxBodyBytes:     4 << 20,
		MaxTokensLimit:   32768,
		DefaultMaxTokens: 4096,
		MaxRetries:       2,
		RetryBase:        100 * time.Millisecond,
		RetryMax:         2 * time.Second,
		NonStreamTimeout: 120 * time.Second,
		IdemCaptureMax:   1 << 20,

		StreamMaxDuration: 5 * time.Minute,
		FirstByteTimeout:  60 * time.Second,
		StreamIdleTimeout: 60 * time.Second,
		// Room to write the response (and a stream's final error event) after the request's own limit. 20 s keeps
		// StaleAfter at 10 minutes with the other defaults.
		ClientWriteTimeout: 20 * time.Second,

		SemanticEmbedModel:   "embed-default",
		SemanticEmbedTimeout: 2 * time.Second,
	}
}

// finishTimeout bounds the wrap-up of one request (settlement, idempotency, cache) after it ended.
const finishTimeout = 5 * time.Second

// LongestRequest is an upper bound on how long one proxied request can hold its resources (balance reservation,
// concurrency slot, idempotency lock), wrap-up included:
//   - a stream stops reading upstream at StreamMaxDuration at the latest (its context carries that deadline);
//   - a non-streaming request is done with upstream after longestNonStream;
//   - writing to the client ends ClientWriteTimeout after that at the latest (writeDeadline), even if the client
//     stops reading;
//   - the wrap-up then has finishTimeout.
//
// The bound is what makes it safe to release a reservation that is older than StaleAfter: no request can still be
// running then.
func (o Options) LongestRequest() time.Duration {
	return max(o.StreamMaxDuration, o.longestNonStream()) + o.ClientWriteTimeout + finishTimeout
}

// longestNonStream is how long a non-streaming request can spend before its response is ready: at most MaxRetries+1
// attempts of at most NonStreamTimeout each, with at most RetryMax of backoff between them, after a semantic-cache
// embedding call of at most SemanticEmbedTimeout.
func (o Options) longestNonStream() time.Duration {
	return o.SemanticEmbedTimeout + time.Duration(o.MaxRetries+1)*o.NonStreamTimeout + time.Duration(o.MaxRetries)*o.RetryMax
}

// writeDeadline is the time by which the whole response must have been written to the client, or zero for none.
// It is counted from arrival, like StreamMaxDuration, so it is one fixed point in time for every write of the
// request (error answers, cache hits and replays included).
func (o Options) writeDeadline(start time.Time, isStream bool) time.Time {
	if o.ClientWriteTimeout <= 0 {
		return time.Time{}
	}
	limit := o.longestNonStream()
	if isStream {
		if o.StreamMaxDuration <= 0 {
			return time.Time{}
		}
		limit = o.StreamMaxDuration
	}
	return start.Add(limit + o.ClientWriteTimeout)
}

// StaleAfter is the age after which a request's leftovers may be treated as abandoned (its instance crashed): the
// reconciler releases reservations older than this, and the idempotency in-progress placeholder and concurrency
// slots expire after it. It is LongestRequest plus a margin of half of it (at least a minute), rounded up to a whole
// minute. With the defaults that is 10 minutes.
//
// Before this was derived, the three were fixed at 10 minutes and streams had no limit at all, so a stream that ran
// longer had its reservation released by the reconciler while it was still running, and was then served for free
// (issue #24).
func (o Options) StaleAfter() time.Duration {
	l := o.LongestRequest()
	d := l + max(l/2, time.Minute)
	if r := d % time.Minute; r != 0 {
		d += time.Minute - r // round up to a whole minute
	}
	return d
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
	Semantic *cache.Semantic      // may be nil (semantic cache off, the default); needs Cache
	Usage    *usage.Writer
	Live     *livefeed.Feed // may be nil (no live feed for the console)
	Metrics  *observability.Metrics
	Breakers *resilience.Registry
	HTTP     *http.Client
	Opt      Options
}

// Routes returns the public routes. Metrics have their own listener (cmd/gateway).
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", h.proxy(epChat))
	mux.HandleFunc("POST /v1/embeddings", h.proxy(epEmbeddings))
	mux.HandleFunc("POST /v1/rerank", h.proxy(epRerank))
	mux.HandleFunc("GET /v1/models", h.models)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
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
	estOutput int   // output tokens estimated from the answer, used when the provider reports no usage
	estimated bool  // prompt and/or completed are estimates (see fillMissingUsage)
	frozen    int64 // amount reserved from the org balance (0 = nothing reserved)
	price     billing.Price
	cached    bool   // served from the response cache
	cacheKey  string // set when a fresh successful response should be written to the cache
	cacheBody []byte
	semBucket string    // semantic-cache bucket; set with semVec when the fresh response should be added to it
	semVec    []float64 // embedding of the last user message, computed during the lookup and reused when storing
	cost      int64     // amount actually charged
	// failedReply: the provider answered 200, but with an error instead of a result (nothing was generated).
	failedReply bool

	stream  bool
	stages  []livefeed.Stage // timing of each pipeline stage, for the request detail view
	errCode string           // machine-readable error code when the request was rejected or failed

	idemKey string
	idemFP  string
	// idemBase is set whenever the request carries an Idempotency-Key, even when the Redis check failed. The balance
	// reservation is then made under a request id derived from it (see billingID), not under the random id.
	idemBase  string
	billingID string              // request id used in the balance ledger; the random id unless idemBase is set
	idemRec   *idempotency.Record // non-nil means there is a successful response that can be replayed
}

// proxy returns the HTTP handler of one endpoint.
func (h *Handler) proxy(ep endpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h.serve(ep, w, r) }
}

// call is the working set of one proxied request. The pipeline stages below are methods on it and each
// returns true when the request may continue; a stage that returns false has already written the response.
type call struct {
	h    *Handler
	ep   endpoint
	w    http.ResponseWriter
	r    *http.Request
	ctx  context.Context
	st   *reqState
	snap *config.Snapshot
	key  *config.APIKey

	raw       []byte
	body      providers.ChatBody
	isStream  bool
	maxTokens int // output tokens to reserve for, over all n completions; only chat generates a variable amount
	routes    []config.Route
}

// serve runs the pipeline. Reading it top to bottom is the life of a request:
// authenticate -> parse -> idempotency -> rate limit -> concurrency -> budget -> cache -> reserve balance -> upstream.
// The deferred finish call releases or settles everything the stages acquired, whatever the exit path.
func (h *Handler) serve(ep endpoint, w http.ResponseWriter, r *http.Request) {
	h.Metrics.APIRequests.Inc() // counted before anything can reject the request: it is load either way
	st := &reqState{id: newRequestID(), start: time.Now(), status: http.StatusOK}
	w.Header().Set("X-Request-Id", st.id)
	ctx := h.startTrace(w, r, ep, st)
	defer st.span.End() // registered first, so it runs last: after finish has put the outcome on the span

	c := &call{h: h, ep: ep, w: w, r: r, ctx: ctx, st: st, snap: h.Cfg.Load()}
	if !c.authenticate() {
		return
	}
	defer h.finish(ctx, st)

	if !c.parseRequest() {
		return
	}
	// A stream may not outlive StreamMaxDuration (counted from arrival): the deadline goes on the context used by
	// every later stage, including the upstream call and the relay. Non-streaming requests are bounded by their
	// attempt timeouts (see LongestRequest).
	if c.isStream && h.Opt.StreamMaxDuration > 0 {
		var cancel context.CancelFunc
		c.ctx, cancel = context.WithDeadline(c.ctx, st.start.Add(h.Opt.StreamMaxDuration))
		defer cancel()
	}
	// The context deadline only stops the upstream side. A client that keeps the connection open but stops reading
	// would block the writes to it without limit (the server has no WriteTimeout, because streams are long), and
	// with them the wrap-up that settles the reservation (issue #35). A write deadline on the connection makes such a
	// write fail instead. net/http clears it when the request ends, so a reused keep-alive connection is not affected.
	if dl := h.Opt.writeDeadline(st.start, c.isStream); !dl.IsZero() {
		if err := http.NewResponseController(w).SetWriteDeadline(dl); err != nil && !errors.Is(err, http.ErrNotSupported) {
			st.log.Warn("setting the client write deadline failed", "err", err)
		}
	}
	if !c.checkIdempotency() || !c.checkRateLimit() || !c.acquireConcurrencySlot() || !c.checkBudget() {
		return
	}
	if c.serveFromCache() || !c.reserveBalance() {
		return
	}
	c.forward()
}

// startTrace continues the caller's trace (W3C traceparent) or starts a new one, and prepares the request logger.
func (h *Handler) startTrace(w http.ResponseWriter, r *http.Request, ep endpoint, st *reqState) context.Context {
	ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, st.span = tracing.Tracer().Start(ctx, "gateway.request", trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("request_id", st.id), attribute.String("http.path", ep.path)))
	st.log = slog.With("request_id", st.id)
	if sc := st.span.SpanContext(); sc.IsValid() {
		st.log = st.log.With("trace_id", sc.TraceID().String())
		w.Header().Set("X-Trace-Id", sc.TraceID().String())
	}
	return ctx
}

// mark records that a pipeline stage ran from the given time until now.
func (st *reqState) mark(name string, from time.Time) {
	st.stages = append(st.stages, livefeed.Stage{
		Name:    name,
		StartMs: float64(from.Sub(st.start).Microseconds()) / 1000,
		DurMs:   float64(time.Since(from).Microseconds()) / 1000,
	})
}

// reject records the status for the wrap-up step and writes an OpenAI-style error.
func (c *call) reject(status int, typ, code, msg string) {
	c.st.status = status
	c.st.errCode = code
	writeError(c.w, status, typ, code, msg)
}

// authenticate checks the API key against the in-memory snapshot (no database access).
func (c *call) authenticate() bool {
	key, err := auth.Authenticate(c.snap, c.r.Header.Get("Authorization"))
	if err != nil {
		status := http.StatusUnauthorized
		if errors.Is(err, auth.ErrDisabled) {
			status = http.StatusForbidden
		}
		c.st.span.SetAttributes(attribute.Int("http.status_code", status))
		c.st.span.SetStatus(codes.Error, "authentication failed")
		writeError(c.w, status, "authentication_error", "invalid_api_key", err.Error())
		return false
	}
	c.key, c.st.key = key, key
	c.st.mark("auth", c.st.start)
	c.st.span.SetAttributes(attribute.Int64("org.id", key.OrgID), attribute.Int64("key.id", key.ID))
	return true
}

// parseRequest reads the size-limited body and resolves the model alias to an ordered list of routes.
func (c *call) parseRequest() bool {
	st, key, h := c.st, c.key, c.h
	raw, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, h.Opt.MaxBodyBytes))
	if err != nil {
		c.reject(http.StatusRequestEntityTooLarge, "invalid_request_error", "body_too_large", "request body too large or unreadable")
		return false
	}
	body, err := providers.ParseChatBody(raw)
	if err != nil {
		c.reject(http.StatusBadRequest, "invalid_request_error", "invalid_json", err.Error())
		return false
	}
	c.raw, c.body = raw, body
	st.alias = body.String("model")
	if st.alias == "" {
		c.reject(http.StatusBadRequest, "invalid_request_error", "missing_model", "missing model field")
		return false
	}
	c.isStream = c.ep.stream && body.Bool("stream")
	st.stream = c.isStream
	if c.ep.kind == "chat" && !c.parseOutputLimit() {
		return false
	}
	if !key.ModelAllowed(st.alias) {
		c.reject(http.StatusForbidden, "permission_error", "model_not_allowed", "this API key may not use model "+st.alias)
		return false
	}
	// Routes are ordered per request: priority groups first, weighted random inside a group.
	c.routes = routing.Order(c.snap.Routes[st.alias], nil)
	if len(c.routes) == 0 {
		c.reject(http.StatusNotFound, "invalid_request_error", "model_not_found", "unknown model "+st.alias)
		return false
	}
	st.estInput = len(c.raw) / 4
	return true
}

// maxCompletions is the largest n (completions per request) accepted, the same limit as OpenAI's.
const maxCompletions = 128

// parseOutputLimit works out how many output tokens to reserve for: the limit of one completion times n, the number
// of completions. If both limit fields are set the larger one counts, because providers differ in which one they obey.
// Without a limit it is DefaultMaxTokens, which the provider is told too (providers.WithOutputLimit).
//
// A negative value must be refused here: it would make the reservations negative, and a negative token reservation
// adds tokens to the key's bucket instead of taking them.
func (c *call) parseOutputLimit() bool {
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		v, _, err := c.body.OptionalInt(field)
		if err != nil || v < 0 {
			c.reject(http.StatusBadRequest, "invalid_request_error", "invalid_max_tokens", field+" must be a non-negative integer")
			return false
		}
		c.maxTokens = max(c.maxTokens, v)
	}
	if c.maxTokens > c.h.Opt.MaxTokensLimit {
		c.reject(http.StatusBadRequest, "invalid_request_error", "max_tokens_too_large",
			fmt.Sprintf("max_tokens and max_completion_tokens must not exceed %d", c.h.Opt.MaxTokensLimit))
		return false
	}
	if c.maxTokens == 0 {
		c.maxTokens = c.h.Opt.DefaultMaxTokens
	}
	// The provider generates and bills every one of the n completions up to max_tokens, and a charge is capped at the
	// reservation, so reserving for one completion would serve the others for free.
	n, set, err := c.body.OptionalInt("n")
	if !set {
		n = 1
	}
	if err != nil || n < 1 || n > maxCompletions {
		c.reject(http.StatusBadRequest, "invalid_request_error", "invalid_n",
			fmt.Sprintf("n must be an integer from 1 to %d", maxCompletions))
		return false
	}
	c.maxTokens *= n
	return true
}

// checkIdempotency replays a stored response for a repeated Idempotency-Key.
// It fails open when Redis errors: the request goes on without the Redis check. A repeat is then still refused with
// 409 before the upstream call, because the balance reservation uses an id derived from the Idempotency-Key and
// collides with the first attempt's (see idemBillingBase). That only works for requests that reserve balance;
// with billing off or a zero price, a repeat during a Redis outage is served and recorded again.
func (c *call) checkIdempotency() bool {
	idk := c.r.Header.Get("Idempotency-Key")
	if idk == "" {
		return true
	}
	st := c.st
	st.idemBase = idemBillingBase(c.key.ID, idk) // applies even without a working Redis check, see idemBillingBase
	if c.h.Idem == nil {
		return true
	}
	fp := idempotency.Fingerprint(c.raw)
	out, rec, err := c.h.Idem.Begin(c.ctx, c.key.ID, idk, fp)
	switch {
	case err != nil:
		st.log.Warn("idempotency check failed, continuing without idempotency", "err", err)
		return true
	case out == idempotency.Replay:
		c.h.Metrics.IdemReplays.Inc()
		c.w.Header().Set("Idempotent-Replayed", "true")
		c.w.Header().Set("Content-Type", rec.ContentType)
		c.w.WriteHeader(rec.Status)
		c.w.Write(rec.Body)
		st.status = -1 // a replay produces no new usage
		return false
	case out == idempotency.InProgress:
		c.reject(http.StatusConflict, "invalid_request_error", "idempotency_in_progress", "a request with the same Idempotency-Key is still being processed")
		return false
	case out == idempotency.Mismatch:
		c.reject(http.StatusUnprocessableEntity, "invalid_request_error", "idempotency_mismatch", "Idempotency-Key was already used with a different request body")
		return false
	}
	st.idemKey, st.idemFP = idk, fp
	return true
}

// idemBillingBase derives the ledger id prefix of an idempotent request from the API key and the Idempotency-Key.
// Two requests that carry the same key therefore reserve balance under the same id, and the second reservation
// fails on UNIQUE(request_id, type) in balance_txns. This is the second line of defense when the Redis check is
// unavailable: a random per-request id could never collide, so it would let a retry through and bill it again.
// The key is hashed so client-chosen text never ends up in the ledger and the id has a fixed length.
func idemBillingBase(keyID int64, idemKey string) string {
	sum := sha256.Sum256([]byte(strconv.FormatInt(keyID, 10) + ":" + idemKey))
	return "idem-" + hex.EncodeToString(sum[:16]) + "-"
}

// checkRateLimit takes RPM and TPM from the key's buckets. The token reservation is the estimated input plus the
// maximum output of all completions; finish refunds the unused part.
func (c *call) checkRateLimit() bool {
	st, key, h := c.st, c.key, c.h
	est := st.estInput + c.maxTokens
	st.limit = ratelimit.Limit{RPM: key.RPM, TPM: key.TPM}
	_, span := tracing.Tracer().Start(c.ctx, "ratelimit")
	t0 := time.Now()
	res := h.Limiter.Allow(c.ctx, key.ID, st.limit, est)
	st.mark("ratelimit", t0)
	span.SetAttributes(attribute.Bool("allowed", res.Allowed), attribute.Bool("degraded", res.Degraded))
	span.End()
	if res.Degraded {
		h.Metrics.LimiterDegrade.Inc()
	}
	if !res.Allowed {
		h.Metrics.RateLimited.WithLabelValues(res.Reason).Inc()
		c.w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(res.RetryAfter.Seconds()))))
		c.reject(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_"+res.Reason,
			"exceeded the "+res.Reason+" limit, please retry later")
		return false
	}
	st.reserved = est
	if key.RPM > 0 {
		c.w.Header().Set("X-RateLimit-Remaining-Requests", strconv.Itoa(res.RPMLeft))
	}
	if key.TPM > 0 {
		c.w.Header().Set("X-RateLimit-Remaining-Tokens", strconv.Itoa(res.TPMLeft))
	}
	return true
}

// acquireConcurrencySlot bounds in-flight requests. Streams can last long, so RPM alone cannot do it.
func (c *call) acquireConcurrencySlot() bool {
	key, h := c.key, c.h
	if h.Sem == nil || key.MaxConcurrency <= 0 {
		return true
	}
	slot, ok, degraded := h.Sem.Acquire(c.ctx, key.ID, key.MaxConcurrency)
	if degraded {
		h.Metrics.LimiterDegrade.Inc()
	}
	if !ok {
		h.Metrics.RateLimited.WithLabelValues("concurrency").Inc()
		c.w.Header().Set("Retry-After", "1")
		c.reject(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_concurrency",
			fmt.Sprintf("too many concurrent requests (limit %d)", key.MaxConcurrency))
		return false
	}
	c.st.slot = slot
	return true
}

// checkBudget enforces the key's daily and monthly spend limits. It is a soft limit and fails open on Redis errors.
func (c *call) checkBudget() bool {
	key, h := c.key, c.h
	if h.Budget == nil {
		return true
	}
	which, err := h.Budget.Exceeded(c.ctx, key.ID, key.DailyBudgetMicros, key.MonthlyBudgetMicros, time.Now())
	if err != nil {
		c.st.log.Warn("budget check failed, continuing", "err", err)
		return true
	}
	if which != "" {
		h.Metrics.RateLimited.WithLabelValues("budget_" + which).Inc()
		c.reject(http.StatusTooManyRequests, "budget_error", "budget_"+which+"_exceeded",
			"the "+which+" budget of this API key is used up")
		return false
	}
	return true
}

// serveFromCache answers a cacheable request from Redis and reports whether it did.
// The cache is checked before the balance is reserved: a hit costs nothing, so looking first saves two MySQL
// writes (reserve and settle) on every hit.
func (c *call) serveFromCache() bool {
	h, st := c.h, c.st
	if h.Cache == nil || !cacheable(c.ep, c.body, c.isStream) {
		return false
	}
	ck, err := cache.Key(c.key.OrgID, c.ep.kind, st.alias, c.body)
	if err != nil {
		return false
	}
	_, span := tracing.Tracer().Start(c.ctx, "cache.lookup")
	t0 := time.Now()
	hit, ok := h.Cache.Get(c.ctx, ck)
	st.mark("cache", t0)
	span.SetAttributes(attribute.Bool("hit", ok))
	span.End()
	if ok {
		h.Metrics.CacheHits.Inc()
		c.w.Header().Set("X-Cache", "HIT")
		h.replyCached(c.w, st, hit)
		return true
	}
	st.cacheKey = ck // a fresh successful response will be written under this key
	return c.serveFromSemanticCache()
}

// serveFromSemanticCache runs only after an exact-cache miss, so an exact repeat never pays for an embedding.
// It embeds the last user message, looks for a near-identical earlier question in the same bucket and, on a match,
// answers with that question's exact-cache entry. Every failure (embedding error or timeout, Redis error, the
// matched entry having expired) is a miss: the request then goes upstream as if the semantic cache were off.
func (c *call) serveFromSemanticCache() bool {
	h, st := c.h, c.st
	if h.Semantic == nil || c.ep.kind != "chat" {
		return false
	}
	bucket, query, ok := cache.SemanticKey(c.key.OrgID, st.alias, c.body)
	if !ok {
		return false
	}
	_, span := tracing.Tracer().Start(c.ctx, "cache.semantic")
	defer span.End()
	t0 := time.Now()
	defer func() {
		st.mark("cache.semantic", t0)
		h.Metrics.SemanticLookup.Observe(time.Since(t0).Seconds())
	}()
	vec, err := h.embed(c.ctx, c.snap, query)
	if err != nil {
		h.Metrics.SemanticLookups.WithLabelValues("error").Inc()
		st.log.Warn("semantic cache embedding failed, treating as a miss", "err", err)
		return false
	}
	st.semBucket, st.semVec = bucket, vec // stored with the fresh response if this lookup misses
	key, score, found, err := h.Semantic.Lookup(c.ctx, bucket, vec)
	if err != nil {
		h.Metrics.SemanticLookups.WithLabelValues("error").Inc()
		st.log.Warn("semantic cache lookup failed, treating as a miss", "err", err)
		return false
	}
	var hit []byte
	if found {
		hit, found = h.Cache.Get(c.ctx, key)
	}
	span.SetAttributes(attribute.Bool("hit", found), attribute.Float64("similarity", score))
	if !found {
		h.Metrics.SemanticLookups.WithLabelValues("miss").Inc()
		return false
	}
	h.Metrics.SemanticLookups.WithLabelValues("hit").Inc()
	st.semBucket, st.semVec = "", nil // the answer is already in the bucket
	// Also store the answer under this request's own exact key, so the same wording asked again is an exact hit
	// and needs no embedding call.
	st.cacheBody = hit
	c.w.Header().Set("X-Cache", "SEMANTIC-HIT")
	c.w.Header().Set("X-Cache-Similarity", strconv.FormatFloat(score, 'f', 4, 64))
	h.replyCached(c.w, st, hit)
	return true
}

// embed returns the embedding of text from the semantic cache's embedding model, called like any other upstream
// request (routes, breakers, retries) but bounded by SemanticEmbedTimeout. The call is the gateway's own cost: it is
// not charged to the org or counted against its rate limit.
func (h *Handler) embed(ctx context.Context, snap *config.Snapshot, text string) ([]float64, error) {
	routes := routing.Order(snap.Routes[h.Opt.SemanticEmbedModel], nil)
	if len(routes) == 0 {
		return nil, fmt.Errorf("embedding model %q has no routes", h.Opt.SemanticEmbedModel)
	}
	ctx, cancel := context.WithTimeout(ctx, h.Opt.SemanticEmbedTimeout)
	defer cancel()
	model, _ := json.Marshal(h.Opt.SemanticEmbedModel)
	input, _ := json.Marshal(text)
	up, fail := h.callUpstream(ctx, snap, "/v1/embeddings", routes, providers.ChatBody{"model": model, "input": input}, false)
	if fail != nil {
		return nil, fmt.Errorf("embedding call failed (status %d): %s", fail.status, fail.msg)
	}
	up.cancel()
	up.resp.Body.Close()
	var out struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(up.body, &out); err != nil || len(out.Data) == 0 || len(out.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("embedding response has no vector")
	}
	return out.Data[0].Embedding, nil
}

// reserveBalance freezes the worst-case cost over all candidate routes (which one will serve is not known yet).
// Billing fails closed: a request that cannot be reserved is not served.
func (c *call) reserveBalance() bool {
	h, st := c.h, c.st
	var maxCost int64
	for _, rt := range c.routes {
		price := c.snap.Prices[config.PriceKey{ProviderID: rt.ProviderID, UpstreamModel: rt.UpstreamModel}]
		if cost := price.Cost(st.estInput, c.maxTokens); cost > maxCost {
			maxCost = cost
		}
	}
	if h.Billing == nil || maxCost == 0 {
		return true
	}
	_, span := tracing.Tracer().Start(c.ctx, "billing.freeze", trace.WithAttributes(attribute.Int64("amount_micros", maxCost)))
	t0 := time.Now()
	st.billingID = st.id
	if st.idemBase != "" {
		// Attempts of one idempotent request are numbered by how many earlier attempts failed without a charge,
		// so a failed attempt can be retried, while a retry of a charged or still running attempt gets the same
		// id as that attempt and is refused below.
		n, err := h.Billing.ReleasedAttempts(c.ctx, st.idemBase)
		if err != nil {
			st.log.Error("balance reservation failed", "err", err)
			c.reject(http.StatusServiceUnavailable, "billing_error", "billing_unavailable", "billing is temporarily unavailable")
			return false
		}
		st.billingID = st.idemBase + strconv.Itoa(n)
	}
	balance, err := h.Billing.Freeze(c.ctx, c.key.OrgID, st.billingID, maxCost)
	st.mark("billing.freeze", t0)
	if err != nil && !errors.Is(err, billing.ErrInsufficient) {
		span.RecordError(err)
	}
	span.End()
	switch {
	case errors.Is(err, billing.ErrDuplicateRequest):
		c.reject(http.StatusConflict, "invalid_request_error", "idempotency_key_reused",
			"a request with the same Idempotency-Key was already charged or is still running; use a new key for a new request")
		return false
	case errors.Is(err, billing.ErrInsufficient):
		h.Metrics.RateLimited.WithLabelValues("balance").Inc()
		c.reject(http.StatusPaymentRequired, "billing_error", "insufficient_balance", "insufficient balance")
		return false
	case err != nil:
		st.log.Error("balance reservation failed", "err", err)
		c.reject(http.StatusServiceUnavailable, "billing_error", "billing_unavailable", "billing is temporarily unavailable")
		return false
	}
	st.frozen = maxCost
	c.w.Header().Set("X-Balance-Remaining-Micros", strconv.FormatInt(balance, 10))
	return true
}

// forward calls the upstream (breaker, retry, failover) and relays the result to the client.
func (c *call) forward() {
	h, st := c.h, c.st
	st.reachedUp = true
	t0 := time.Now()
	up, fail := h.callUpstream(c.ctx, c.snap, c.ep.path, c.routes, c.body, c.isStream)
	st.mark("upstream", t0) // for streams this is the time to the first byte
	if fail != nil {
		c.relayFailure(fail)
		return
	}
	defer up.cancel()
	defer up.resp.Body.Close()
	st.provider, st.upModel = up.prov, up.route.UpstreamModel
	st.price = c.snap.Prices[config.PriceKey{ProviderID: up.prov.ID, UpstreamModel: up.route.UpstreamModel}]
	c.w.Header().Set("X-Gateway-Provider", up.prov.Name)

	t1 := time.Now()
	if c.isStream {
		h.replyStream(c.w, c.r.Context(), c.ctx, st, up)
	} else {
		h.replyNonStream(c.w, st, up)
	}
	st.mark("response", t1)
}

// relayFailure turns a failed upstream call into the response the client gets.
func (c *call) relayFailure(fail *upstreamFail) {
	switch {
	case fail.clientGone && c.r.Context().Err() == nil:
		// The client is still there: the request's own deadline (StreamMaxDuration) passed before any byte came.
		c.reject(http.StatusGatewayTimeout, "timeout_error", "stream_max_duration",
			"the stream did not start within the maximum stream duration")
	case fail.clientGone:
		c.st.status = 499 // nginx convention: client closed the connection
	case fail.passthrough != nil:
		// The upstream rejected the request itself (4xx): the caller is told as is.
		c.st.status = fail.passthrough.status
		c.st.errCode = "upstream_rejected"
		c.w.Header().Set("Content-Type", "application/json")
		c.w.WriteHeader(fail.passthrough.status)
		c.w.Write(fail.passthrough.body)
	case fail.notSent:
		c.reject(fail.status, "invalid_request_error", fail.code, fail.msg)
	default:
		c.reject(fail.status, "upstream_error", fail.code, fail.msg)
	}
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
