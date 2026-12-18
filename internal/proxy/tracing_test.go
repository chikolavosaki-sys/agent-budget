package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// traceOptions is budgetSetup with a tracer that keeps finished spans in memory.
func traceOptions(t *testing.T) (Options, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	opts, _ := budgetSetup(t)
	opts.Tracer = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test")
	return opts, rec
}

// waitForSpans waits until n spans have ended. The agent can have the whole
// answer a moment before the proxy ends the span, so we poll briefly.
func waitForSpans(t *testing.T, rec *tracetest.SpanRecorder, n int) []sdktrace.ReadOnlySpan {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(rec.Ended()) < n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	spans := rec.Ended()
	if len(spans) != n {
		t.Fatalf("%d spans ended, want %d", len(spans), n)
	}
	return spans
}

// spanAttrs returns the attributes of span as a map, for easy checks.
func spanAttrs(span sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	m := map[attribute.Key]attribute.Value{}
	for _, kv := range span.Attributes() {
		m[kv.Key] = kv.Value
	}
	return m
}

// postStream sends one streaming chat request and reads the whole stream.
func postStream(t *testing.T, proxyURL string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		proxyURL+"/v1/chat/completions", strings.NewReader(streamRequest))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+keyBot)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func TestTraceOfOneCall(t *testing.T) {
	opts, rec := traceOptions(t)
	proxyURL, _ := newTestProxyWithOptions(t, (&countingProvider{response: fakeAnswer}).ServeHTTP, opts)
	if status, _ := postChat(t, proxyURL, bearer(keyBot)); status != http.StatusOK {
		t.Fatalf("status %d, want 200", status)
	}

	span := waitForSpans(t, rec, 1)[0]
	if span.Name() != "chat" || span.SpanKind() != trace.SpanKindClient {
		t.Errorf("span %q kind %v, want \"chat\" kind client", span.Name(), span.SpanKind())
	}
	if span.Status().Code != codes.Unset {
		t.Errorf("status %v, want unset for a successful call", span.Status())
	}
	got := spanAttrs(span)
	for key, want := range map[attribute.Key]attribute.Value{
		"gen_ai.operation.name":      attribute.StringValue("chat"),
		"gen_ai.provider.name":       attribute.StringValue("openai"),
		"gen_ai.agent.name":          attribute.StringValue("bot"),
		"agentbudget.team":           attribute.StringValue("pay"),
		"gen_ai.request.stream":      attribute.BoolValue(false),
		"gen_ai.response.model":      attribute.StringValue("fake-model"),
		"gen_ai.usage.input_tokens":  attribute.IntValue(12),
		"gen_ai.usage.output_tokens": attribute.IntValue(34),
	} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key].String(), want.String())
		}
	}
	assertNoSecrets(t, fmt.Sprint(span.Attributes(), span.Name(), span.Status()))
}

// A stream's tokens arrive in its last chunk. They are on the span only if
// the span ends after the stream does.
func TestTraceCoversWholeStream(t *testing.T) {
	opts, rec := traceOptions(t)
	proxyURL, _ := newTestProxyWithOptions(t, streamingProvider(t, nil), opts)
	postStream(t, proxyURL)

	got := spanAttrs(waitForSpans(t, rec, 1)[0])
	if got["gen_ai.request.stream"] != attribute.BoolValue(true) {
		t.Errorf("gen_ai.request.stream = %v, want true", got["gen_ai.request.stream"].String())
	}
	if got["gen_ai.usage.output_tokens"] != attribute.IntValue(34) {
		t.Errorf("output tokens = %v, want 34: the span ended before the stream", got["gen_ai.usage.output_tokens"].String())
	}
}

func TestTraceOnlyForCallsMade(t *testing.T) {
	opts, rec := traceOptions(t)
	proxyURL, _ := newTestProxyWithOptions(t, (&countingProvider{response: fakeAnswer}).ServeHTTP, opts)

	postChat(t, proxyURL, bearer("ab-wrong-SECRET")) // 401: no call
	postChat(t, proxyURL, bearer(keyBot))            // 46 of 50 used
	postChat(t, proxyURL, bearer(keyBot))            // 92 of 50 used (soft limit)
	if status, _ := postChat(t, proxyURL, bearer(keyBot)); status != http.StatusTooManyRequests {
		t.Fatalf("third call: status %d, want 429", status)
	}
	time.Sleep(50 * time.Millisecond) // give a wrong extra span time to show up
	waitForSpans(t, rec, 2)
}

func TestTraceMarksFailures(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL, _ := url.Parse(dead.URL)
	dead.Close()

	for _, tc := range []struct {
		name     string
		start    func(t *testing.T, opts Options) string // returns the proxy URL
		wantType string
	}{
		{
			name: "provider answers 500",
			start: func(t *testing.T, opts Options) string {
				provider := &countingProvider{status: http.StatusInternalServerError, response: `{"error":"boom"}`}
				u, _ := newTestProxyWithOptions(t, provider.ServeHTTP, opts)
				return u
			},
			wantType: "500",
		},
		{
			name:     "provider unreachable",
			start:    func(t *testing.T, opts Options) string { return startProxy(t, deadURL, opts) },
			wantType: "upstream_unreachable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, rec := traceOptions(t)
			postChat(t, tc.start(t, opts), bearer(keyBot))

			span := waitForSpans(t, rec, 1)[0]
			got := spanAttrs(span)
			if span.Status().Code != codes.Error || got["error.type"] != attribute.StringValue(tc.wantType) {
				t.Errorf("status %v, error.type %v; want Error and %q", span.Status(), got["error.type"].String(), tc.wantType)
			}
			if _, ok := got["gen_ai.usage.input_tokens"]; ok {
				t.Error("a failed call must not report tokens")
			}
		})
	}
}
