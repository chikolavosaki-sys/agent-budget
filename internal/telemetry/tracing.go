package telemetry

import (
	"context"
	"fmt"
	"os"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// serviceName is how the proxy shows up in Jaeger and Prometheus.
const serviceName = "agent-budget-proxy"

// scopeName names the code that creates our spans and metrics.
const scopeName = "agent-budget"

// Span attribute names from the GenAI semantic conventions (see metrics.go).
const (
	attrInputTokens   = "gen_ai.usage.input_tokens"  //nolint:gosec // G101: a name, not a credential
	attrOutputTokens  = "gen_ai.usage.output_tokens" //nolint:gosec // G101: a name, not a credential
	attrRequestStream = "gen_ai.request.stream"
	attrErrorType     = "error.type"
)

// serviceResource describes this process to Jaeger and Prometheus.
func serviceResource() *resource.Resource {
	return resource.NewSchemaless(attribute.String("service.name", serviceName))
}

// TracingEnabled reports whether an OTLP endpoint is configured, for example
// OTEL_EXPORTER_OTLP_ENDPOINT=http://jaeger:4318.
func TracingEnabled() bool {
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" ||
		os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}

// NewTracing returns the tracer for one span per LLM call, and a function that
// sends the last spans when the proxy stops. Without an OTLP endpoint the
// tracer does nothing. Spans are sent in the background, in batches: a slow or
// missing collector never slows down a request; when the queue is full, new
// spans are dropped.
func NewTracing(ctx context.Context) (trace.Tracer, func(context.Context) error, error) {
	if !TracingEnabled() {
		return noop.NewTracerProvider().Tracer(scopeName), func(context.Context) error { return nil }, nil
	}
	// Reads the standard OTEL_EXPORTER_OTLP_* variables (endpoint, headers, ...).
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("trace exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(serviceResource()),
	)
	return tp.Tracer(scopeName), tp.Shutdown, nil
}

// StartInference starts the span of one LLM call. The caller must end it once
// the whole answer, stream included, has reached the agent. Like Call, it
// carries no prompt, answer or key.
func StartInference(ctx context.Context, tracer trace.Tracer, c Call, stream bool) (context.Context, trace.Span) {
	return tracer.Start(ctx, c.Operation,
		trace.WithSpanKind(trace.SpanKindClient), // we are the client of the LLM provider
		trace.WithAttributes(
			attribute.String(attrOperation, c.Operation),
			attribute.String(attrProvider, providerOpenAI),
			attribute.String(attrAgent, c.Agent),
			attribute.String(attrTeam, c.Team),
			attribute.Bool(attrRequestStream, stream),
		))
}

// SpanUsage adds the model and the tokens of a finished call to the span in
// ctx. Without a span it does nothing.
func SpanUsage(ctx context.Context, model string, input, output int) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String(attrResponseModel, model),
		attribute.Int(attrInputTokens, input),
		attribute.Int(attrOutputTokens, output),
	)
}

// SpanError marks the span in ctx as failed. errType must be a short fixed
// value, such as an HTTP status code or "upstream_unreachable", never an error
// message: messages can contain user text.
func SpanError(ctx context.Context, errType string) {
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String(attrErrorType, errType))
	span.SetStatus(codes.Error, errType)
}
