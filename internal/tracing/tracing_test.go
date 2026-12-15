package tracing

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
)

// Without an endpoint, Init must succeed, keep the no-op provider and still install the propagator.
func TestInitIsNoopWithoutEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	shutdown, err := Init(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, span := Tracer().Start(context.Background(), "x")
	if span.SpanContext().IsValid() {
		t.Fatal("the no-op tracer must not produce valid span contexts")
	}
	span.End()
	if len(otel.GetTextMapPropagator().Fields()) == 0 {
		t.Fatal("the W3C propagator must be installed even when export is off")
	}
}

// With an endpoint configured Init builds a real provider (nothing is sent until a span ends).
func TestInitWithEndpointCreatesRealProvider(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	prev := otel.GetTracerProvider()
	shutdown, err := Init(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { shutdown(context.Background()); otel.SetTracerProvider(prev) }()
	_, span := Tracer().Start(context.Background(), "x")
	defer span.End()
	if !span.SpanContext().IsValid() {
		t.Fatal("a real provider must produce valid span contexts")
	}
}
