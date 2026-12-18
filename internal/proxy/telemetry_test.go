package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chikolavosaki-sys/agent-budget/internal/telemetry"
)

// metricsSetup is budgetSetup with real metrics; page() reads GET /metrics.
func metricsSetup(t *testing.T, provider http.HandlerFunc) (proxyURL string, page func() string) {
	t.Helper()
	metrics, handler, err := telemetry.NewMetrics()
	if err != nil {
		t.Fatal(err)
	}
	opts, _ := budgetSetup(t)
	opts.Telemetry = metrics
	proxyURL, _ = newTestProxyWithOptions(t, provider, opts)
	return proxyURL, func() string {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return rec.Body.String()
	}
}

// metricLine returns the line of metric for agent, or "" if there is none.
func metricLine(page, metric, agent string) string {
	for line := range strings.Lines(page) {
		if strings.HasPrefix(line, metric+"{") && strings.Contains(line, `gen_ai_agent_name="`+agent+`"`) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

const (
	inputTotal   = "gen_ai_client_inference_usage_input_tokens_total"
	outputTotal  = "gen_ai_client_inference_usage_output_tokens_total"
	blockedTotal = "agentbudget_requests_blocked_total"
)

func TestMetricsCountTokensAndBlocks(t *testing.T) {
	provider := &countingProvider{response: fakeAnswer} // 12 in + 34 out
	proxyURL, page := metricsSetup(t, provider.ServeHTTP)

	// bot has 50 tokens: 46 used, 92 used, then blocked.
	for i, want := range []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests} {
		if got, _ := postChat(t, proxyURL, bearer(keyBot)); got != want {
			t.Fatalf("request %d: status %d, want %d", i+1, got, want)
		}
	}
	// A wrong key is not a budget block.
	if got, _ := postChat(t, proxyURL, bearer("ab-wrong-SECRET")); got != http.StatusUnauthorized {
		t.Fatalf("wrong key: status %d, want 401", got)
	}

	p := page()
	for metric, want := range map[string]string{inputTotal: " 24", outputTotal: " 68", blockedTotal: " 1"} {
		line := metricLine(p, metric, "bot")
		if !strings.HasSuffix(line, want) || !strings.Contains(line, `agentbudget_team="pay"`) {
			t.Errorf("%s for bot = %q, want team pay and value%s", metric, line, want)
		}
	}
	if line := metricLine(p, inputTotal, "bot"); !strings.Contains(line, `gen_ai_operation_name="chat"`) {
		t.Errorf("operation should be chat: %q", line)
	}
	if n := strings.Count(p, blockedTotal+"{"); n != 1 {
		t.Errorf("%d blocked lines, want 1 (the 401 must not count)", n)
	}
	assertNoSecrets(t, p)
}

func TestMetricsCountStreams(t *testing.T) {
	proxyURL, page := metricsSetup(t, streamingProvider(t, nil))
	postStream(t, proxyURL)

	p := page()
	if metricLine(p, inputTotal, "bot") == "" || metricLine(p, outputTotal, "bot") == "" {
		t.Errorf("stream was not counted:\n%s", p)
	}
}

func TestMetricsIgnoreFailedCalls(t *testing.T) {
	provider := &countingProvider{status: http.StatusInternalServerError, response: `{"error":"boom"}`}
	proxyURL, page := metricsSetup(t, provider.ServeHTTP)
	postChat(t, proxyURL, bearer(keyBot))
	if line := metricLine(page(), inputTotal, "bot"); line != "" {
		t.Errorf("a failed call must not count tokens: %s", line)
	}
}

func TestOperation(t *testing.T) {
	for path, want := range map[string]string{
		"/v1/chat/completions": "chat",
		"/v1/completions":      "text_completion",
		"/v1/embeddings":       "embeddings",
		"/v1/models":           "other",
		"/random/12345":        "other",
		"":                     "other",
	} {
		if got := operation(path); got != want {
			t.Errorf("operation(%q) = %q, want %q", path, got, want)
		}
	}
}
