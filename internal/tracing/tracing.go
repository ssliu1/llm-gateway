// Package tracing sets up OpenTelemetry distributed tracing.
//
// Tracing is off unless OTEL_EXPORTER_OTLP_ENDPOINT is set. When it is off the global tracer provider stays the
// OpenTelemetry no-op implementation, so the instrumentation in the request path costs almost nothing.
package tracing

import (
	"context"
	"fmt"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// TracerName is the instrumentation scope used by all spans created in this project.
const TracerName = "github.com/ssliu1/llm-gateway"

// Tracer returns the tracer used by the gateway. It resolves the global provider on every call, so tests can swap
// the provider with otel.SetTracerProvider.
func Tracer() trace.Tracer { return otel.Tracer(TracerName) }

// Init configures the global tracer provider and the W3C trace-context propagator.
// It returns a shutdown function that flushes pending spans; the function is always safe to call.
//
// The exporter is configured through the standard OTEL_EXPORTER_OTLP_* environment variables
// (for example OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318); OTEL_SERVICE_NAME overrides the service name.
func Init(ctx context.Context, defaultService string) (func(context.Context) error, error) {
	// The propagator is installed even when export is off, so an incoming traceparent is still honoured and
	// forwarded to upstream providers.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		return func(context.Context) error { return nil }, nil
	}
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("create OTLP trace exporter: %w", err)
	}
	name := os.Getenv("OTEL_SERVICE_NAME")
	if name == "" {
		name = defaultService
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(attribute.String("service.name", name)))
	if err != nil {
		return nil, fmt.Errorf("create trace resource: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		// Batching keeps exporting off the request path.
		sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(2*time.Second)),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}
