package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ssliu1/llm-gateway/internal/billing"
	"github.com/ssliu1/llm-gateway/internal/livefeed"
	"github.com/ssliu1/llm-gateway/internal/tracing"
	"github.com/ssliu1/llm-gateway/internal/usage"
)

// finish is the wrap-up that runs once when a request ends, whichever way it ended. Every resource a pipeline
// stage acquired (rate-limit tokens, concurrency slot, balance reservation, idempotency lock) is settled or
// released here, so no early return in the pipeline can leak one.
func (h *Handler) finish(ctx context.Context, st *reqState) {
	if st.status == -1 { // idempotent replay
		return
	}
	// The client may be gone and ctx cancelled, but the wrap-up must still run: use an independent context.
	bg, cancel := context.WithTimeout(context.Background(), finishTimeout)
	defer cancel()
	defer annotateSpan(st) // the span itself is ended by serve after finish returns

	fillMissingUsage(st)
	prompt, completed := st.prompt, st.completed

	st.slot.Release(bg) // nil-safe
	h.settleRateLimit(bg, st, prompt+completed)
	h.settleBalance(bg, st, prompt, completed)
	if st.unsettled == 0 {
		h.correctBudget(bg, st)
	}
	h.storeCache(bg, st)
	h.completeIdempotency(bg, st)
	st.took = time.Since(st.start)
	if st.unsettled > 0 {
		later := *st // serve still uses st
		h.settling.Add(1)
		go func() {
			defer h.settling.Add(-1)
			h.settleLater(&later)
			h.record(&later, prompt, completed)
		}()
		return
	}
	h.record(st, prompt, completed)
}

// record writes down what the request used and cost: metrics, usage event, live feed.
func (h *Handler) record(st *reqState, prompt, completed int) {
	h.recordSpend(st)
	if st.reachedUp {
		h.recordUsage(st, prompt, completed)
	}
	h.publishLive(st, prompt, completed)
}

// fillMissingUsage estimates the tokens of a request that a provider worked on without reporting usage: the stream was
// cut before the usage chunk, or the provider never sends one. Without this such requests were almost free. Counts
// that were reported are kept, and all-zero usage means "not reported", because every request has input.
//
// The estimate is charged like reported usage, so settlement caps it at the reservation. Cached answers and requests
// no provider answered cost nothing, and neither does a complete reply that is only an error.
func fillMissingUsage(st *reqState) {
	if st.provider == nil || st.cached || st.prompt > 0 || (st.failedReply && st.status == http.StatusOK) {
		return
	}
	st.estimated = true
	st.prompt = st.estInput
	if st.completed == 0 {
		st.completed = st.estOutput
	}
}

// annotateSpan puts the outcome on the request span.
func annotateSpan(st *reqState) {
	st.span.SetAttributes(
		attribute.Int("http.status_code", st.status), attribute.String("model", st.alias),
		attribute.Bool("cached", st.cached), attribute.Int("tokens.prompt", st.prompt), attribute.Int("tokens.cached_prompt", st.cachedPrompt),
		attribute.Int("tokens.completion", st.completed),
		attribute.Int64("cost_micros", st.cost), attribute.Int64("ttft_ms", st.ttft.Milliseconds()))
	if st.provider != nil {
		st.span.SetAttributes(attribute.String("provider", st.provider.Name))
	}
	if st.status >= 500 {
		st.span.SetStatus(codes.Error, "request failed")
	}
}

// settleRateLimit refunds the part of the token reservation that was not used.
func (h *Handler) settleRateLimit(ctx context.Context, st *reqState, actualTokens int) {
	if st.reserved == 0 {
		return
	}
	if st.cached {
		actualTokens = 0 // nothing was consumed upstream: give the whole reservation back
	}
	h.Limiter.Settle(ctx, st.key.ID, st.limit, st.reserved, actualTokens)
}

// settleBalance charges the real cost and returns the rest of the reservation. A request that never reached a
// provider, or produced no billable tokens, releases the whole reservation.
func (h *Handler) settleBalance(ctx context.Context, st *reqState, prompt, completed int) {
	if st.frozen == 0 || h.Billing == nil {
		return
	}
	var cost int64
	if st.provider != nil {
		cost = st.price.Cost(prompt, st.cachedPrompt, completed)
	}
	_, span := tracing.Tracer().Start(trace.ContextWithSpan(ctx, st.span), "billing.settle", trace.WithAttributes(attribute.Int64("cost_micros", cost)))
	t0 := time.Now()
	defer func() { st.mark("billing.settle", t0) }()
	var err error
	if cost == 0 {
		err = h.Billing.Release(ctx, st.key.OrgID, st.billingID)
	} else {
		st.cost, err = h.Billing.Settle(ctx, st.key.OrgID, st.billingID, cost)
	}
	span.End()
	if err == nil {
		if st.cost < cost {
			// The provider wrote more than max_tokens allows. The charge stops at the reservation, so the balance cannot
			// go below zero; the operator pays the rest and should be able to see that.
			st.log.Warn("answer cost more than was reserved", "provider", st.provider.Name, "completion_tokens", completed,
				"cost_micros", cost, "charged_micros", st.cost)
		}
		return
	}
	st.log.Error("balance settlement failed", "err", err)
	// Nothing to charge, or it can never work: the reconciler returns the reservation. Otherwise try again, see settleLater.
	if cost > 0 && !errors.Is(err, billing.ErrAlreadyClosed) && !errors.Is(err, billing.ErrNoFreeze) {
		st.unsettled = cost
	}
}

// settleRetries are the pauses before each new try to charge a request, a bit more than a minute and a half in total.
// That is much less than the spare time in StaleAfter, so the reconciler cannot have released the reservation yet.
var settleRetries = []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second, 60 * time.Second}

// settleLater charges a request whose settlement failed, after the client has its answer. Without it, a database that
// hangs for a few seconds gave away every answer that ended in that time: the reservation was returned in full and the
// usage event said it cost nothing. Trying again is safe, because a reservation can only be closed once.
//
// If the gateway stops or the database stays away for longer, the reservation is returned as before.
func (h *Handler) settleLater(st *reqState) {
	for i, pause := range settleRetries {
		time.Sleep(pause)
		ctx, cancel := context.WithTimeout(context.Background(), finishTimeout)
		charged, err := h.Billing.Settle(ctx, st.key.OrgID, st.billingID, st.unsettled)
		if errors.Is(err, billing.ErrAlreadyClosed) {
			// An earlier try did reach the database, only its answer was lost. Settle charges at most the reservation.
			charged, err = min(st.unsettled, st.frozen), nil
		}
		if err == nil {
			st.cost = charged
			h.correctBudget(ctx, st)
			cancel()
			st.log.Info("balance settled late", "try", i+1, "cost_micros", charged)
			return
		}
		cancel()
		st.log.Warn("balance settlement failed again", "try", i+1, "err", err)
	}
	st.log.Error("giving up on the settlement, this request was not charged", "cost_micros", st.unsettled)
}

// WaitSettled waits until no request is waiting for settleLater, at most for the given time. Call it at shutdown.
func (h *Handler) WaitSettled(atMost time.Duration) {
	for deadline := time.Now().Add(atMost); h.settling.Load() > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			slog.Warn("stopping with requests that could not be charged", "count", h.settling.Load())
			return
		}
	}
}

// recordSpend adds the charged amount to the cost metric.
func (h *Handler) recordSpend(st *reqState) {
	if st.cost <= 0 {
		return
	}
	h.Metrics.Cost.WithLabelValues(st.alias).Add(float64(st.cost))
}

// correctBudget replaces the money held under the key's budgets by the cost that was charged, 0 if nothing was.
func (h *Handler) correctBudget(ctx context.Context, st *reqState) {
	if !st.budgetHeld {
		return
	}
	if err := h.Budget.Correct(ctx, st.budgetCall, st.cost); err != nil {
		// The hold expires by itself. This cost is then missing from the budgets, not from the balance.
		st.log.Warn("recording budget spend failed", "err", err)
	}
}

// storeCache writes a fresh successful response to the cache.
func (h *Handler) storeCache(ctx context.Context, st *reqState) {
	if st.cacheBody == nil || h.Cache == nil || st.status != http.StatusOK {
		return
	}
	if err := h.Cache.Set(ctx, st.cacheKey, st.cacheBody); err != nil {
		st.log.Warn("writing cache failed", "err", err)
		return
	}
	// The semantic entry only points at the exact entry just written, so it is added after it.
	if st.semVec != nil && h.Semantic != nil {
		if err := h.Semantic.Add(ctx, st.semBucket, st.semVec, st.cacheKey); err != nil {
			st.log.Warn("writing semantic cache failed", "err", err)
		}
	}
}

// completeIdempotency stores a successful response for replay, or releases the lock after a failure.
func (h *Handler) completeIdempotency(ctx context.Context, st *reqState) {
	if st.idemKey == "" || h.Idem == nil {
		return
	}
	// A provider can answer 200 with only an error in it. That is a failure too, unless it was charged: a second attempt
	// under the same key would then be refused, so the client gets the stored reply instead.
	if st.idemRec == nil || (st.failedReply && st.cost == 0 && st.unsettled == 0) {
		h.Idem.Abort(ctx, st.key.ID, st.idemKey) // failures are not stored, so the client may retry with the same key
		return
	}
	if err := h.Idem.Complete(ctx, st.key.ID, st.idemKey, st.idemFP, *st.idemRec); err != nil {
		st.log.Warn("failed to save idempotent response", "err", err)
	}
}

// recordUsage updates the Prometheus metrics and queues the usage event.
func (h *Handler) recordUsage(st *reqState, prompt, completed int) {
	provName, provID := providerLabel(st), int64(0)
	if st.provider != nil {
		provID = st.provider.ID
	}
	h.Metrics.Requests.WithLabelValues(st.alias, provName, strconv.Itoa(st.status)).Inc()
	if st.estimated {
		h.Metrics.UsageEstimated.WithLabelValues(provName, strconv.Itoa(st.status)).Inc()
	}
	h.Metrics.Duration.WithLabelValues(st.alias).Observe(st.took.Seconds())
	if st.ttft > 0 {
		h.Metrics.TTFT.WithLabelValues(st.alias).Observe(st.ttft.Seconds())
	}
	h.Metrics.Tokens.WithLabelValues(st.alias, "prompt").Add(float64(prompt))
	h.Metrics.Tokens.WithLabelValues(st.alias, "completion").Add(float64(completed))
	h.Usage.Record(usage.Event{
		RequestID: st.id, RunID: st.runID, KeyID: st.key.ID, ProjectID: st.key.ProjectID, OrgID: st.key.OrgID,
		ModelAlias: st.alias, ProviderID: provID, UpstreamModel: st.upModel,
		PromptTokens: prompt, CachedPromptTokens: st.cachedPrompt, CompletionTokens: completed,
		CostMicros: st.cost, Cached: st.cached,
		LatencyMs: int(st.took.Milliseconds()), TTFTMs: int(st.ttft.Milliseconds()), Status: st.status,
	})
}

// providerLabel names where the answer came from: the provider, "cache", or "none" when no provider was reached.
func providerLabel(st *reqState) string {
	switch {
	case st.cached:
		return "cache"
	case st.provider != nil:
		return st.provider.Name
	}
	return "none"
}

// publishLive adds the finished request to the in-memory feed behind the console's Requests page.
func (h *Handler) publishLive(st *reqState, prompt, completed int) {
	if h.Live == nil {
		return
	}
	e := livefeed.Event{
		Time: time.Now(), RequestID: st.id, KeyID: st.key.ID, KeyPrefix: st.key.Prefix, OrgID: st.key.OrgID,
		Model: st.alias, Provider: providerLabel(st), UpstreamModel: st.upModel, Status: st.status, ErrorCode: st.errCode,
		Cached: st.cached, Stream: st.stream, LatencyMs: int(st.took.Milliseconds()), TTFTMs: int(st.ttft.Milliseconds()),
		PromptTokens: prompt, CachedPromptTokens: st.cachedPrompt, CompletionTokens: completed,
		CostMicros: st.cost, Stages: st.stages,
	}
	if sc := st.span.SpanContext(); sc.IsValid() {
		e.TraceID = sc.TraceID().String()
	}
	h.Live.Publish(e)
}
