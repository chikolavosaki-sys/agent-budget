package playground

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
	"github.com/chikolavosaki-sys/agent-budget/internal/proxy"
	"github.com/chikolavosaki-sys/agent-budget/internal/state"
)

const (
	testKey     = "ab-playground-test-key"
	upstreamKey = "real-provider-key"
	secretQ     = "what is the secret word zebra-42?"
)

// fakeLLM answers chat completions like an OpenAI-compatible provider and
// remembers what it was sent.
type fakeLLM struct {
	mu       sync.Mutex
	calls    int
	lastBody map[string]any
	lastAuth string
	content  string
	finish   string
	block    chan struct{} // if set, every call waits until it is closed
}

func (f *fakeLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.calls++
	f.lastBody, f.lastAuth = body, r.Header.Get("Authorization")
	content, finish, block := f.content, f.finish, f.block
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model": "demo",
		"choices": []map[string]any{{
			"message":       map[string]string{"role": "assistant", "content": content},
			"finish_reason": finish,
		}},
		"usage": map[string]int{"prompt_tokens": 20, "completion_tokens": 30, "total_tokens": 50},
	})
}

func (f *fakeLLM) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type setup struct {
	h    *Handler
	llm  *fakeLLM
	live *state.State
	logs *bytes.Buffer
}

// newSetup wires the playground to a real proxy and budget state, with a fake
// provider behind them. The team "demo" has budget tokens per day.
func newSetup(t *testing.T, budget int64, cfg Config) *setup {
	t.Helper()
	llm := &fakeLLM{content: "Budgets stop runaway agents.", finish: "stop"}
	srv := httptest.NewServer(llm)
	t.Cleanup(srv.Close)
	upstream, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	live := state.New()
	if err := live.Apply(agents.File{
		Teams:  []agents.Team{{Name: "demo", Budget: budget, Period: "Day"}},
		Agents: []agents.Agent{{Name: "playground-bot", Team: "demo", Owner: "demo", KeySHA256: agents.HashKey(testKey)}},
	}); err != nil {
		t.Fatal(err)
	}

	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(&lockedWriter{w: logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p, err := proxy.New(upstream, proxy.Options{Logger: logger, Agents: live, Budget: live, UpstreamKey: upstreamKey})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Key == "" {
		cfg.Key = testKey
	}
	if cfg.Model == "" {
		cfg.Model = "demo"
	}
	h, err := New(cfg, p, live, logger)
	if err != nil {
		t.Fatal(err)
	}
	return &setup{h: h, llm: llm, live: live, logs: logs}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (s *setup) do(method, path, body string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	w := httptest.NewRecorder()
	s.h.ServeHTTP(w, r)
	return w
}

func askJSON(q string) string {
	b, _ := json.Marshal(map[string]string{"question": q})
	return string(b)
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("response is not JSON: %v\n%s", err, w.Body)
	}
	return v
}

func TestPageIsServedWithSecurityHeaders(t *testing.T) {
	s := newSetup(t, 1000, Config{})
	tests := []struct {
		path, wantType, wantText string
	}{
		{"/playground/", "text/html", "<title>agent-budget playground</title>"},
		{"/playground/app.js", "javascript", "textContent"},
		{"/playground/style.css", "text/css", "--accent"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			w := s.do("GET", tt.path, "")
			if w.Code != http.StatusOK {
				t.Fatalf("status %d", w.Code)
			}
			if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, tt.wantType) {
				t.Errorf("Content-Type %q, want %q", ct, tt.wantType)
			}
			if !strings.Contains(w.Body.String(), tt.wantText) {
				t.Errorf("body does not contain %q", tt.wantText)
			}
			if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
				t.Errorf("Content-Security-Policy = %q", csp)
			}
			if w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Error("X-Content-Type-Options: nosniff is missing")
			}
		})
	}
	if w := s.do("GET", "/playground", ""); w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != "/playground/" {
		t.Errorf("/playground: %d to %q, want a 301 to /playground/", w.Code, w.Header().Get("Location"))
	}
	if w := s.do("GET", "/playground/../budgets", ""); w.Code == http.StatusOK {
		t.Error("a path outside the playground must not be served")
	}
}

// The page must never put server text into the page as HTML.
func TestScriptNeverRendersHTML(t *testing.T) {
	js, err := static.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval("} {
		if bytes.Contains(js, []byte(bad)) {
			t.Errorf("app.js uses %s; set text with textContent only", bad)
		}
	}
}

func TestAskGoesThroughTheProxy(t *testing.T) {
	s := newSetup(t, 10000, Config{MaxAnswerTokens: 300, ReasoningEffort: "low"})
	w := s.do("POST", "/playground/ask", askJSON("  Why budgets?  "))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	a := decode[answer](t, w)
	if a.Answer != "Budgets stop runaway agents." || a.InputTokens != 20 || a.OutputTokens != 30 || a.Note != "" {
		t.Errorf("answer = %+v", a)
	}

	body := s.llm.lastBody
	if body["model"] != "demo" || body["reasoning_effort"] != "low" {
		t.Errorf("model %v, reasoning_effort %v", body["model"], body["reasoning_effort"])
	}
	if granted, _ := body["max_completion_tokens"].(float64); granted <= 0 || granted > 300 {
		t.Errorf("max_completion_tokens = %v, want 1..300", body["max_completion_tokens"])
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v, want a system and a user message", msgs)
	}
	if user, _ := msgs[1].(map[string]any); user["content"] != "Why budgets?" {
		t.Errorf("user message = %v, want the trimmed question", user)
	}
	if s.llm.lastAuth != "Bearer "+upstreamKey {
		t.Error("the provider must get the real key, never the playground's virtual key")
	}

	b := decode[budgetView](t, s.do("GET", "/playground/budget", ""))
	if b.Limit != 10000 || b.Used != 50 || b.Remaining != 9950 || b.Reserved != 0 {
		t.Errorf("budget = %+v, want limit 10000, used 50 (20 in + 30 out)", b)
	}
	if b.ResetsAt == nil || !b.ResetsAt.After(time.Now()) {
		t.Errorf("resetsAt = %v, want the next midnight UTC", b.ResetsAt)
	}
}

func TestAskRefusesBadQuestions(t *testing.T) {
	s := newSetup(t, 10000, Config{MaxQuestionChars: 10})
	tests := []struct {
		name, body, want string
	}{
		{"empty", askJSON(""), "Type a question"},
		{"only spaces", askJSON("   \n "), "Type a question"},
		{"too long", askJSON("12345678901"), "at most 10 characters"},
		{"not JSON", "why?", "Send JSON"},
		{"unknown field", `{"question":"hi","model":"gpt-expensive"}`, "Send JSON"},
		{"body too big", askJSON(strings.Repeat("x", 5000)), "Send JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := s.do("POST", "/playground/ask", tt.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400", w.Code)
			}
			if e := decode[map[string]string](t, w)["error"]; !strings.Contains(e, tt.want) {
				t.Errorf("error %q, want it to contain %q", e, tt.want)
			}
		})
	}
	// Characters, not bytes: ten 4-byte emoji are a 10-character question.
	if w := s.do("POST", "/playground/ask", askJSON(strings.Repeat("🙂", 10))); w.Code != http.StatusOK {
		t.Errorf("10 emoji: status %d, want 200", w.Code)
	}
	if n := s.llm.callCount(); n != 1 {
		t.Errorf("the provider was called %d times, want 1 (only the valid question)", n)
	}
}

func TestAskWhenTheBudgetIsUsedUp(t *testing.T) {
	s := newSetup(t, 300, Config{})
	answered := 0
	var w *httptest.ResponseRecorder
	for range 20 { // each answered question uses 50 tokens and needs ~70 for its prompt
		if w = s.do("POST", "/playground/ask", askJSON("again")); w.Code != http.StatusOK {
			break
		}
		answered++
	}
	if w.Code != http.StatusTooManyRequests || answered == 0 {
		t.Fatalf("after %d answers: status %d, want 429: %s", answered, w.Code, w.Body)
	}
	if e := decode[map[string]string](t, w)["error"]; !strings.Contains(e, "used up") {
		t.Errorf("error = %q", e)
	}
	if n := s.llm.callCount(); n != answered {
		t.Errorf("the provider was called %d times for %d answers: a blocked call must never reach it", n, answered)
	}
	if b := decode[budgetView](t, s.do("GET", "/playground/budget", "")); b.Used+b.Reserved > b.Limit {
		t.Errorf("budget overspent: %+v", b)
	}
}

func TestAskExplainsAnAnswerSpentOnThinking(t *testing.T) {
	s := newSetup(t, 10000, Config{})
	s.llm.content, s.llm.finish = "", "length"
	a := decode[answer](t, s.do("POST", "/playground/ask", askJSON("think hard")))
	if a.Answer != "" || !strings.Contains(a.Note, "thinking") {
		t.Errorf("answer = %+v, want an empty answer and a note about thinking", a)
	}
}

func TestAskLimitsVisitorsAtOnce(t *testing.T) {
	s := newSetup(t, 10000, Config{MaxConcurrent: 1})
	s.llm.block = make(chan struct{})

	first := make(chan int)
	go func() { first <- s.do("POST", "/playground/ask", askJSON("slow")).Code }()
	for s.llm.callCount() == 0 { // wait until the first question holds the only slot
		time.Sleep(time.Millisecond)
	}
	w := s.do("POST", "/playground/ask", askJSON("second"))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Errorf("second question: status %d, Retry-After %q; want 503 with Retry-After", w.Code, w.Header().Get("Retry-After"))
	}
	close(s.llm.block)
	if code := <-first; code != http.StatusOK {
		t.Errorf("first question: status %d", code)
	}
	if w := s.do("POST", "/playground/ask", askJSON("third")); w.Code != http.StatusOK {
		t.Errorf("after the slot is free: status %d", w.Code)
	}
}

func TestQuestionAndAnswerAreNeverLogged(t *testing.T) {
	s := newSetup(t, 10000, Config{})
	s.llm.content = "the answer is mango-77"
	s.do("POST", "/playground/ask", askJSON(secretQ))
	for _, secret := range []string{"zebra-42", "mango-77", testKey} {
		if strings.Contains(s.logs.String(), secret) {
			t.Errorf("the log contains %q:\n%s", secret, s.logs)
		}
	}
	if !strings.Contains(s.logs.String(), "playground-bot") {
		t.Error("the call should still be logged by agent name (sanity check that logs were captured)")
	}
}

func TestUnknownKeyIsReportedAsNotSetUp(t *testing.T) {
	s := newSetup(t, 10000, Config{Key: "ab-not-in-any-budget"})
	w := s.do("POST", "/playground/ask", askJSON("hello"))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("ask: status %d, want 503", w.Code)
	}
	if w := s.do("GET", "/playground/budget", ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("budget: status %d, want 503", w.Code)
	}
	if n := s.llm.callCount(); n != 0 {
		t.Errorf("the provider was called %d times, want 0", n)
	}
}

func TestNewChecksItsConfig(t *testing.T) {
	live := state.New()
	api := http.NotFoundHandler()
	tests := []struct {
		name string
		cfg  Config
	}{
		{"no key", Config{Model: "m"}},
		{"no model", Config{Key: "k"}},
		{"negative cap", Config{Key: "k", Model: "m", MaxAnswerTokens: -1}},
	}
	for _, tt := range tests {
		if _, err := New(tt.cfg, api, live, nil); err == nil {
			t.Errorf("%s: New should fail", tt.name)
		}
	}
	if _, err := New(Config{Key: "k", Model: "m"}, nil, live, nil); err == nil {
		t.Error("New without a proxy should fail")
	}
}

func TestParseConfig(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	if _, ok, err := ParseConfig(env(nil)); ok || err != nil {
		t.Errorf("no PLAYGROUND_KEY: ok %v err %v, want off", ok, err)
	}
	cfg, ok, err := ParseConfig(env(map[string]string{
		"PLAYGROUND_KEY": "k", "PLAYGROUND_MAX_ANSWER_TOKENS": "600", "PLAYGROUND_REASONING_EFFORT": "low",
	}))
	if !ok || err != nil || cfg.Model != "demo" || cfg.MaxAnswerTokens != 600 || cfg.ReasoningEffort != "low" {
		t.Errorf("cfg %+v ok %v err %v", cfg, ok, err)
	}
	for _, bad := range []string{"0", "-5", "lots"} {
		if _, _, err := ParseConfig(env(map[string]string{"PLAYGROUND_KEY": "k", "PLAYGROUND_MAX_ANSWER_TOKENS": bad})); err == nil {
			t.Errorf("PLAYGROUND_MAX_ANSWER_TOKENS=%q should fail", bad)
		}
	}
}
