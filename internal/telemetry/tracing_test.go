package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTracingOffWithoutEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	tracer, shutdown, err := NewTracing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, span := StartInference(t.Context(), tracer, Call{Agent: "bot", Operation: "chat"}, false)
	span.End()
	if span.IsRecording() {
		t.Error("without an endpoint, spans must not be recorded")
	}
	if err := shutdown(t.Context()); err != nil {
		t.Errorf("shutdown: %v", err)
	}
}

// The collector (Jaeger) is down: spans are still made, nothing blocks, and
// shutdown gives up when its deadline passes.
func TestTracingCollectorDown(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close() // nothing listens on this address any more
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", dead.URL)

	tracer, shutdown, err := NewTracing(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	ctx, span := StartInference(t.Context(), tracer, Call{Agent: "bot", Team: "pay", Operation: "chat"}, false)
	SpanUsage(ctx, "demo", 12, 34)
	span.End()
	if !span.SpanContext().IsValid() {
		t.Error("with an endpoint, spans should be real (have a trace ID)")
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("making a span took %v; it must not wait for the collector", took)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start = time.Now()
	_ = shutdown(ctx) // an error is expected: the spans could not be sent
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("shutdown took %v; it must stop at its deadline", took)
	}
}

func TestServiceNameInMetrics(t *testing.T) {
	m, h := newTestMetrics(t)
	m.Tokens(t.Context(), Call{Agent: "bot", Team: "pay", Model: "demo", Operation: "chat"}, 1, 1)
	wantLine(t, scrape(t, h), "target_info", "1", `service_name="agent-budget-proxy"`)
}
