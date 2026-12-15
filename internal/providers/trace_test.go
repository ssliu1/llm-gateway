package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/ssliu1/llm-gateway/internal/config"
)

// The caller's trace context must be forwarded to the upstream provider as a traceparent header.
func TestUpstreamRequestCarriesTraceparent(t *testing.T) {
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	tp := sdktrace.NewTracerProvider()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	defer func() { otel.SetTracerProvider(prevTP); otel.SetTextMapPropagator(prevProp) }()

	var got string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("traceparent")
		w.Write([]byte(`{}`))
	}))
	defer up.Close()

	ctx, span := otel.Tracer("test").Start(context.Background(), "root")
	defer span.End()
	body, _ := ParseChatBody([]byte(`{"model":"m","messages":[]}`))
	prov := &config.Provider{Kind: "openai_compat", BaseURL: up.URL}
	resp, err := Do(ctx, NewHTTPClient(0), prov, "/v1/chat/completions", "m", body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	want := span.SpanContext().TraceID().String()
	if len(got) < 55 || got[3:35] != want {
		t.Fatalf("upstream traceparent = %q, want trace id %s", got, want)
	}
}
