package telemetry

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// scrape reads the metrics page the way Prometheus does.
func scrape(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics: status %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

// wantLine fails unless page has a line for metric with every label and value.
func wantLine(t *testing.T, page, metric, value string, labels ...string) {
	t.Helper()
lines:
	for line := range strings.Lines(page) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, metric+"{") || !strings.HasSuffix(line, "} "+value) {
			continue
		}
		for _, l := range labels {
			if !strings.Contains(line, l) {
				continue lines
			}
		}
		return
	}
	t.Errorf("no line %s{%s} %s in:\n%s", metric, strings.Join(labels, ","), value, page)
}

func newTestMetrics(t *testing.T) (*Metrics, http.Handler) {
	t.Helper()
	m, h, err := NewMetrics()
	if err != nil {
		t.Fatal(err)
	}
	return m, h
}

func TestTokensPerAgentAndTeam(t *testing.T) {
	m, h := newTestMetrics(t)
	invoice := Call{Agent: "invoice-bot", Team: "payments", Model: "demo", Operation: "chat"}
	search := Call{Agent: "search-bot", Team: "search", Model: "demo", Operation: "chat"}
	m.Tokens(t.Context(), invoice, 11, 5)
	m.Tokens(t.Context(), invoice, 11, 5)
	m.Tokens(t.Context(), search, 3, 0)

	page := scrape(t, h)
	wantLine(t, page, "gen_ai_client_inference_usage_input_tokens_total", "22",
		`gen_ai_agent_name="invoice-bot"`, `agentbudget_team="payments"`,
		`gen_ai_response_model="demo"`, `gen_ai_operation_name="chat"`)
	wantLine(t, page, "gen_ai_client_inference_usage_output_tokens_total", "10", `gen_ai_agent_name="invoice-bot"`)
	wantLine(t, page, "gen_ai_client_inference_usage_input_tokens_total", "3", `gen_ai_agent_name="search-bot"`)

	for line := range strings.Lines(page) {
		if strings.Contains(line, "output_tokens_total{") && strings.Contains(line, "search-bot") {
			t.Errorf("zero tokens must not be recorded: %s", line)
		}
	}
}

func TestBlocked(t *testing.T) {
	m, h := newTestMetrics(t)
	c := Call{Agent: "invoice-bot", Team: "payments"}
	m.Blocked(t.Context(), c)
	m.Blocked(t.Context(), c)
	wantLine(t, scrape(t, h), "agentbudget_requests_blocked_total", "2",
		`gen_ai_agent_name="invoice-bot"`, `agentbudget_team="payments"`)
}

// TestConcurrentTokens must be run with -race.
func TestConcurrentTokens(t *testing.T) {
	m, h := newTestMetrics(t)
	c := Call{Agent: "bot", Team: "team", Model: "demo", Operation: "chat"}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 100 {
				m.Tokens(t.Context(), c, 1, 2)
			}
		})
	}
	wg.Wait()
	page := scrape(t, h)
	wantLine(t, page, "gen_ai_client_inference_usage_input_tokens_total", "2000", `gen_ai_agent_name="bot"`)
	wantLine(t, page, "gen_ai_client_inference_usage_output_tokens_total", "4000", `gen_ai_agent_name="bot"`)
}
