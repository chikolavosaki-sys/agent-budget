// Package telemetry explains spend: who used how many tokens, and who was
// blocked. It never enforces budgets (D-001).
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// Names from the OpenTelemetry GenAI semantic conventions. They are still in
// "Development" and may change, so they live only here:
// https://github.com/open-telemetry/semantic-conventions-genai
const (
	metricInputTokens  = "gen_ai.client.inference.usage.input_tokens"  //nolint:gosec // G101: a name, not a credential
	metricOutputTokens = "gen_ai.client.inference.usage.output_tokens" //nolint:gosec // G101: a name, not a credential

	attrOperation     = "gen_ai.operation.name"
	attrProvider      = "gen_ai.provider.name"
	attrTokenModality = "gen_ai.token.modality" //nolint:gosec // G101: a name, not a credential
	attrAgent         = "gen_ai.agent.name"
	attrResponseModel = "gen_ai.response.model"
)

// Our own names, for things the conventions do not cover.
const (
	metricBlocked = "agentbudget.requests.blocked"
	attrTeam      = "agentbudget.team"
)

// providerOpenAI names the API format we speak, not the company behind it.
const providerOpenAI = "openai"

// Call says who made an LLM request and which model answered. It has no field
// for prompts, answers or keys, so they cannot end up in telemetry.
type Call struct {
	Agent     string
	Team      string
	Model     string // as reported by the provider, not by the agent
	Operation string // for example "chat"
}

// Metrics counts tokens and blocked requests. It is safe for concurrent use.
type Metrics struct {
	input   metric.Int64Counter
	output  metric.Int64Counter
	blocked metric.Int64Counter
}

// NewMetrics returns the counters and the handler that shows them to
// Prometheus. Every call has its own registry, so tests do not share numbers.
func NewMetrics() (*Metrics, http.Handler, error) {
	reg := prometheus.NewRegistry()
	exporter, err := otelprom.New(otelprom.WithRegisterer(reg))
	if err != nil {
		return nil, nil, fmt.Errorf("prometheus exporter: %w", err)
	}
	meter := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(exporter),
		sdkmetric.WithResource(serviceResource()),
	).Meter(scopeName)

	var m Metrics
	var errIn, errOut, errBlocked error
	m.input, errIn = meter.Int64Counter(metricInputTokens,
		metric.WithUnit("{token}"), metric.WithDescription("Input (prompt) tokens used."))
	m.output, errOut = meter.Int64Counter(metricOutputTokens,
		metric.WithUnit("{token}"), metric.WithDescription("Output (completion) tokens used."))
	m.blocked, errBlocked = meter.Int64Counter(metricBlocked,
		metric.WithUnit("{request}"), metric.WithDescription("Requests refused because a budget was used up."))
	if err := errors.Join(errIn, errOut, errBlocked); err != nil {
		return nil, nil, fmt.Errorf("create metrics: %w", err)
	}
	return &m, promhttp.HandlerFor(reg, promhttp.HandlerOpts{}), nil
}

// Tokens adds the tokens of one finished request.
func (m *Metrics) Tokens(ctx context.Context, c Call, input, output int) {
	attrs := metric.WithAttributes(
		attribute.String(attrOperation, c.Operation),
		attribute.String(attrProvider, providerOpenAI),
		// The provider does not split tokens into text, image or audio for us;
		// the conventions ask for "unknown" in that case.
		attribute.String(attrTokenModality, "unknown"),
		attribute.String(attrAgent, c.Agent),
		attribute.String(attrTeam, c.Team),
		attribute.String(attrResponseModel, c.Model),
	)
	// The conventions allow only values above zero.
	if input > 0 {
		m.input.Add(ctx, int64(input), attrs)
	}
	if output > 0 {
		m.output.Add(ctx, int64(output), attrs)
	}
}

// Blocked counts one request refused because a budget was used up.
func (m *Metrics) Blocked(ctx context.Context, c Call) {
	m.blocked.Add(ctx, 1, metric.WithAttributes(
		attribute.String(attrAgent, c.Agent),
		attribute.String(attrTeam, c.Team),
	))
}
