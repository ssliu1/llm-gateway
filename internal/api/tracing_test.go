package api_test

import (
	"context"
	"io"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

// installRecorder swaps in an in-memory tracer provider for one test and restores the previous one afterwards.
func installRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		tp.Shutdown(context.Background())
	})
	return rec
}

func spanNames(rec *tracetest.SpanRecorder) map[string]int {
	out := map[string]int{}
	for _, s := range rec.Ended() {
		out[s.Name()]++
	}
	return out
}

// A request joins the caller's trace, every pipeline stage gets a span, and the trace id is returned to the client.
func TestTraceJoinsCallerAndCoversPipeline(t *testing.T) {
	rec := installRecorder(t)
	_, do := newEnv(t, setup{billing: true, balance: 10_000_000})

	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	resp := do("/v1/chat/completions", chatBody, map[string]string{
		"traceparent": "00-" + traceID + "-00f067aa0ba902b7-01",
	})
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Trace-Id"); got != traceID {
		t.Fatalf("X-Trace-Id = %q, want the caller's trace id", got)
	}
	names := spanNames(rec)
	for _, want := range []string{"gateway.request", "ratelimit", "billing.freeze", "upstream.attempt", "billing.settle"} {
		if names[want] != 1 {
			t.Errorf("expected exactly one %q span, got %d (all: %v)", want, names[want], names)
		}
	}
	for _, s := range rec.Ended() {
		if s.SpanContext().TraceID().String() != traceID {
			t.Errorf("span %q is in trace %s, not the caller's", s.Name(), s.SpanContext().TraceID())
		}
		if s.Name() == "gateway.request" && s.Parent().SpanID().String() != "00f067aa0ba902b7" {
			t.Errorf("root span parent = %s, want the caller's span", s.Parent().SpanID())
		}
	}
}

// Without a traceparent header the gateway starts a fresh trace; a failover shows up as two upstream attempts.
func TestTraceShowsFailoverAttempts(t *testing.T) {
	rec := installRecorder(t)
	e, do := newEnv(t, setup{providers: 2, samePriority: false})
	e.mocks[0].SetFaults(mockprovider.Faults{Down: true})

	resp := do("/v1/chat/completions", chatBody, nil)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Trace-Id") == "" {
		t.Fatal("a new trace id must be returned when the caller sent none")
	}
	if n := spanNames(rec)["upstream.attempt"]; n < 2 {
		t.Fatalf("failover must produce at least two upstream.attempt spans, got %d", n)
	}
}

// With tracing off (the default no-op provider) nothing breaks and no trace header is added.
func TestNoTracerConfiguredIsHarmless(t *testing.T) {
	_, do := newEnv(t, setup{})
	resp := do("/v1/chat/completions", chatBody, nil)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Trace-Id") != "" {
		t.Fatalf("status=%d trace header=%q", resp.StatusCode, resp.Header.Get("X-Trace-Id"))
	}
}
