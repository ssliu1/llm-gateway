package api

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/tracing"
)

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
	notSent     bool // this provider cannot serve the request, so nothing was sent to it
	status      int
	code, msg   string
	passthrough *struct {
		status int
		body   []byte
	} // upstream returned 4xx: pass it through to the client unchanged
}

// BreakerStates returns the breaker state of every enabled provider by name. It is read on every metrics scrape, because
// a breaker also changes without a request: through health probes and by time.
func (h *Handler) BreakerStates() map[string]float64 {
	states := map[string]float64{}
	for id, p := range h.Cfg.Load().Providers {
		states[p.Name] = float64(h.Breakers.Get(id).State())
	}
	return states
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
//   - A route whose provider cannot take the request (providers.RequestError) is dropped: nothing was sent, so the breaker
//     does not count it, it uses up no attempt and there is no wait. If no route is left the caller gets a 400.
//   - Retry and failover only happen before "the client has received any byte": a streaming request counts as successful only once Peek got the first byte,
//     a non-streaming request only once the body has been read completely.
//   - Backoff listens to ctx and stops immediately when the client disconnects.
func (h *Handler) callUpstream(ctx context.Context, log *slog.Logger, snap *config.Snapshot, path string, routes []config.Route, body providers.ChatBody, isStream bool) (*upstreamOK, *upstreamFail) {
	failed := make([]bool, len(routes))
	lastMsg := ""
	var notSent *upstreamFail // why the last dropped route could not take the request
	for attempt := 0; attempt <= h.Opt.MaxRetries; {
		idx, br := h.pick(routes, failed)
		if idx < 0 {
			break // no route left, or every provider is circuit-broken
		}
		rt := routes[idx]
		prov := snap.Providers[rt.ProviderID]

		// Every attempt gets its own cancel: a non-streaming one also a timeout, a streaming one is cancelled by the
		// first-byte and idle timers.
		var reqCtx context.Context
		var cancel context.CancelFunc
		if isStream {
			reqCtx, cancel = context.WithCancel(ctx)
		} else {
			reqCtx, cancel = context.WithTimeout(ctx, h.Opt.NonStreamTimeout)
		}
		ok, fail, retryable := h.tryOnce(ctx, reqCtx, cancel, path, prov, rt, br, body, isStream)
		if ok != nil {
			return ok, nil
		}
		cancel()
		if ctx.Err() != nil {
			// tryOnce has already returned the breaker slot (Release); releasing again here could free a trial
			// slot that another request has taken in the meantime.
			return nil, &upstreamFail{clientGone: true}
		}
		if fail.notSent {
			notSent = fail
			routes = slices.Concat(routes[:idx], routes[idx+1:]) // a copy: the caller still uses its slice
			failed = slices.Delete(failed, idx, idx+1)
			continue
		}
		if !retryable {
			return nil, fail
		}
		failed[idx] = true
		lastMsg = fail.msg
		h.Metrics.Failover.WithLabelValues(prov.Name).Inc()
		attempt++
		// Also logged when a later attempt succeeds: usage rows and the client's answer don't show that it was needed.
		log.Warn("upstream attempt failed", "provider", prov.Name, "upstream_model", rt.UpstreamModel, "attempt", attempt, "err", fail.msg)
		if attempt <= h.Opt.MaxRetries {
			if err := resilience.Sleep(ctx, resilience.Backoff(attempt-1, h.Opt.RetryBase, h.Opt.RetryMax)); err != nil {
				return nil, &upstreamFail{clientGone: true}
			}
		}
	}
	if notSent != nil && len(routes) == 0 {
		return nil, notSent
	}
	if lastMsg == "" {
		return nil, &upstreamFail{status: http.StatusServiceUnavailable, code: "no_available_provider", msg: "all upstream providers are currently unavailable (circuit open)"}
	}
	return nil, &upstreamFail{status: http.StatusBadGateway, code: "upstream_failed", msg: "upstream call failed: " + lastMsg}
}

// tryOnce makes one upstream attempt. It returns (success result, failure info, whether it may be retried).
//
// clientCtx is the client's request context; ctx is this attempt's context, which may also carry the per-attempt
// timeout of non-streaming calls. Every path out of tryOnce reports to the breaker exactly once, with Record or
// Release, so a half-open trial slot can never be left taken.
func (h *Handler) tryOnce(clientCtx, ctx context.Context, cancel context.CancelFunc, path string, prov *config.Provider, rt config.Route,
	br *resilience.Breaker, body providers.ChatBody, isStream bool) (*upstreamOK, *upstreamFail, bool) {

	markFail := func(msg string) (*upstreamOK, *upstreamFail, bool) {
		if clientCtx.Err() != nil {
			// The client went away: says nothing about the provider. Only give back the trial slot, if this was one.
			br.Release()
		} else {
			// Anything else is the provider's failure, including this attempt's own timeout (NonStreamTimeout
			// expired while the body was still being read). Before, that timeout looked like a client cancellation
			// because only ctx.Err() was checked, so it was never counted and a half-open trial slot leaked.
			br.Record(false)
		}
		return nil, &upstreamFail{msg: msg}, true
	}

	// One span per upstream attempt (retries and failover each get their own). For streams it ends at the first byte.
	ctx, span := tracing.Tracer().Start(ctx, "upstream.attempt", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("provider", prov.Name), attribute.String("upstream_model", rt.UpstreamModel), attribute.Bool("stream", isStream)))
	defer span.End()

	if path == epChat.path {
		body = providers.WithOutputLimit(body, prov, h.Opt.DefaultMaxTokens)
	}
	resp, err := providers.Do(ctx, h.HTTP, prov, path, rt.UpstreamModel, body)
	if err != nil {
		span.RecordError(err)
		var bad *providers.RequestError
		if errors.As(err, &bad) {
			span.SetStatus(codes.Error, "request not sent")
			br.Release() // no verdict on the provider; gives back the trial slot, if this was one
			return nil, &upstreamFail{notSent: true, status: http.StatusBadRequest, code: bad.Code, msg: bad.Msg}, false
		}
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
		return nil, &upstreamFail{passthrough: &struct {
			status int
			body   []byte
		}{resp.StatusCode, b}}, false
	}

	ok := &upstreamOK{prov: prov, route: rt, br: br, resp: resp, cancel: cancel}
	if isStream {
		ok.reader = bufio.NewReaderSize(resp.Body, 64<<10)
		// Wait for the first byte: if it never comes nothing was output yet, so retry is still possible. The response
		// header timeout does not cover this wait, so an upstream that sends headers and then stalls needs its own
		// limit; without it the request waited until the client gave up, and the breaker never saw a failure.
		var noFirstByte atomic.Bool
		var timer *time.Timer
		if h.Opt.FirstByteTimeout > 0 {
			timer = time.AfterFunc(h.Opt.FirstByteTimeout, func() { noFirstByte.Store(true); cancel() })
		}
		_, err := ok.reader.Peek(1)
		if timer != nil {
			timer.Stop()
		}
		if err != nil {
			resp.Body.Close()
			if noFirstByte.Load() {
				return markFail("no first byte within " + h.Opt.FirstByteTimeout.String() + " after the response headers")
			}
			return markFail("waiting for first byte failed: " + err.Error())
		}
		if noFirstByte.Load() { // the timer fired just as the byte arrived: the request was cancelled anyway
			resp.Body.Close()
			return markFail("no first byte within " + h.Opt.FirstByteTimeout.String() + " after the response headers")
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
	return ok, nil, false
}
