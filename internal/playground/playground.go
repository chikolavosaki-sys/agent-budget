// Package playground serves a public demo page for agent-budget. A visitor
// types one question; the proxy answers it as one fixed agent (for example
// playground-bot) through its normal path: key check, reserve, provider call,
// settle. The page shows that agent's team budget going down, and refusing
// calls once it is used up (D-015).
//
// What a visitor sends is never logged or stored: not the question, not the
// answer, not their address.
package playground

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
)

// Defaults for the zero values in Config.
const (
	DefaultMaxQuestionChars = 500
	DefaultMaxAnswerTokens  = 800
	DefaultMaxConcurrent    = 4
)

const (
	maxRequestBody  = 4 << 10 // a 500-character question is at most 2 KiB of UTF-8
	maxAPIResponse  = 1 << 20 // far above any capped answer
	systemPrompt    = "You are the assistant on the public demo page of agent-budget, an open-source proxy that enforces token budgets for AI agents on Kubernetes. Answer the visitor's question briefly and clearly, in at most 150 words."
	contentSecurity = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

//go:embed static
var static embed.FS

// Budgets is what the playground needs from the live budget state.
type Budgets interface {
	Lookup(key string) (agents.Agent, bool)
	Snapshot(ctx context.Context) (meter.Snapshot, error)
}

// Config sets up the playground.
type Config struct {
	// Key is the virtual key of the agent that answers visitors. Its
	// TokenBudget (best with period: Day) is the shared demo budget.
	Key string
	// Model is sent to the provider; visitors cannot choose it.
	Model string
	// MaxAnswerTokens caps each answer, reasoning included (0 = default).
	MaxAnswerTokens int64
	// MaxQuestionChars limits a question, in characters (0 = default).
	MaxQuestionChars int
	// MaxConcurrent limits questions answered at the same time by this
	// process; more get 503 (0 = default).
	MaxConcurrent int
	// ReasoningEffort is sent as reasoning_effort when set (for reasoning
	// models such as gpt-oss: "low" leaves more of the cap for the answer).
	ReasoningEffort string
}

// Handler serves /playground/… . Create it with New.
type Handler struct {
	cfg     Config
	api     http.Handler // the proxy: answers /v1/chat/completions
	budgets Budgets
	logger  *slog.Logger
	slots   chan struct{} // one value per question being answered
	mux     *http.ServeMux
}

// New returns the playground. api is the proxy handler that the questions go
// through, so they are checked and counted like any agent's call.
func New(cfg Config, api http.Handler, budgets Budgets, logger *slog.Logger) (*Handler, error) {
	switch {
	case cfg.Key == "":
		return nil, errors.New("playground: a key is required")
	case cfg.Model == "":
		return nil, errors.New("playground: a model is required")
	case api == nil || budgets == nil:
		return nil, errors.New("playground: the proxy and the budget state are required")
	case cfg.MaxAnswerTokens < 0 || cfg.MaxQuestionChars < 0 || cfg.MaxConcurrent < 0:
		return nil, errors.New("playground: limits must not be negative")
	}
	if cfg.MaxAnswerTokens == 0 {
		cfg.MaxAnswerTokens = DefaultMaxAnswerTokens
	}
	if cfg.MaxQuestionChars == 0 {
		cfg.MaxQuestionChars = DefaultMaxQuestionChars
	}
	if cfg.MaxConcurrent == 0 {
		cfg.MaxConcurrent = DefaultMaxConcurrent
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	h := &Handler{cfg: cfg, api: api, budgets: budgets, logger: logger,
		slots: make(chan struct{}, cfg.MaxConcurrent), mux: http.NewServeMux()}

	h.mux.Handle("GET /playground", http.RedirectHandler("/playground/", http.StatusMovedPermanently))
	h.mux.HandleFunc("GET /playground/{$}", h.file("static/index.html"))
	h.mux.HandleFunc("GET /playground/app.js", h.file("static/app.js"))
	h.mux.HandleFunc("GET /playground/style.css", h.file("static/style.css"))
	h.mux.HandleFunc("POST /playground/ask", h.ask)
	h.mux.HandleFunc("GET /playground/budget", h.budget)
	return h, nil
}

// MaxAnswerTokens is the answer cap in use (the default when Config left it 0).
func (h *Handler) MaxAnswerTokens() int64 { return h.cfg.MaxAnswerTokens }

// ServeHTTP adds the security headers to every playground response.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Content-Security-Policy", contentSecurity) // only our own script and style may run
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Referrer-Policy", "no-referrer")
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) file(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, static, name)
	}
}

// answer is what /playground/ask returns.
type answer struct {
	Answer       string `json:"answer"`
	FinishReason string `json:"finishReason,omitempty"`
	Note         string `json:"note,omitempty"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
}

func (h *Handler) ask(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	var in struct {
		Question string `json:"question"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		fail(w, http.StatusBadRequest, `Send JSON like {"question": "…"}.`)
		return
	}
	q := strings.TrimSpace(in.Question)
	switch {
	case q == "":
		fail(w, http.StatusBadRequest, "Type a question first.")
		return
	case !utf8.ValidString(q):
		fail(w, http.StatusBadRequest, "The question is not valid text.")
		return
	case utf8.RuneCountInString(q) > h.cfg.MaxQuestionChars:
		fail(w, http.StatusBadRequest, fmt.Sprintf("Questions can be at most %d characters.", h.cfg.MaxQuestionChars))
		return
	}

	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		w.Header().Set("Retry-After", "5")
		fail(w, http.StatusServiceUnavailable, "Many visitors are asking right now. Try again in a few seconds.")
		return
	}

	res, err := h.call(r.Context(), q)
	if err != nil {
		if r.Context().Err() != nil {
			return // the visitor left; the proxy has already settled the call
		}
		h.logger.Error("playground: call failed", slog.String("error", err.Error()))
		fail(w, http.StatusBadGateway, "The AI model did not answer. Try again later.")
		return
	}
	h.reply(w, res)
}

// call sends the question through the proxy as the playground's agent.
func (h *Handler) call(ctx context.Context, question string) (*recorder, error) {
	body := map[string]any{
		"model": h.cfg.Model,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": question},
		},
		"max_completion_tokens": h.cfg.MaxAnswerTokens,
	}
	if h.cfg.ReasoningEffort != "" {
		body["reasoning_effort"] = h.cfg.ReasoningEffort
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.cfg.Key)
	req.Header.Set("Content-Type", "application/json")

	rec := &recorder{header: http.Header{}, limit: maxAPIResponse}
	h.api.ServeHTTP(rec, req)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if rec.truncated {
		return nil, errors.New("answer larger than 1 MiB")
	}
	return rec, nil
}

// reply turns the proxy's answer into a short message for the page.
func (h *Handler) reply(w http.ResponseWriter, res *recorder) {
	switch res.status {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		fail(w, http.StatusTooManyRequests, "Today's demo budget is used up, so agent-budget is blocking new calls (HTTP 429). It refills at 00:00 UTC.")
		return
	case http.StatusServiceUnavailable:
		fail(w, http.StatusServiceUnavailable, "The budget store cannot be reached, so every call is refused (agent-budget fails closed). Try again later.")
		return
	case http.StatusUnauthorized, http.StatusForbidden:
		h.logger.Error("playground: the proxy refused the playground key; is its TokenBudget applied?", slog.Int("status", res.status))
		fail(w, http.StatusServiceUnavailable, "The playground is not set up right now. Try again later.")
		return
	default:
		h.logger.Warn("playground: provider error", slog.Int("status", res.status))
		fail(w, http.StatusBadGateway, "The AI model did not answer. Try again later.")
		return
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(res.body.Bytes(), &out); err != nil || len(out.Choices) == 0 {
		h.logger.Warn("playground: unreadable answer from the provider")
		fail(w, http.StatusBadGateway, "The AI model sent an answer we could not read. Try again later.")
		return
	}
	a := answer{
		Answer:       strings.TrimSpace(out.Choices[0].Message.Content),
		FinishReason: out.Choices[0].FinishReason,
		InputTokens:  out.Usage.PromptTokens,
		OutputTokens: out.Usage.CompletionTokens,
	}
	switch {
	case a.Answer == "" && a.FinishReason == "length":
		a.Note = "The model spent its whole answer allowance on thinking and wrote no answer. The tokens still count. Try a shorter or simpler question."
	case a.FinishReason == "length":
		a.Note = "The answer was cut off at its token cap."
	}
	writeJSON(w, http.StatusOK, a)
}

// budgetView is what /playground/budget returns: the team budget the
// playground's agent spends.
type budgetView struct {
	Limit     int64      `json:"limit"`
	Used      int64      `json:"used"`
	Reserved  int64      `json:"reserved"`
	Remaining int64      `json:"remaining"`
	ResetsAt  *time.Time `json:"resetsAt,omitempty"`
}

func (h *Handler) budget(w http.ResponseWriter, r *http.Request) {
	a, ok := h.budgets.Lookup(h.cfg.Key)
	if !ok {
		fail(w, http.StatusServiceUnavailable, "The playground is not set up right now.")
		return
	}
	snap, err := h.budgets.Snapshot(r.Context())
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "The budget store cannot be reached.")
		return
	}
	for _, t := range snap.Teams {
		if t.Name != a.Team || t.Limit == nil {
			continue
		}
		v := budgetView{Limit: *t.Limit, Used: t.Used, Reserved: t.Reserved, ResetsAt: t.ResetsAt}
		if t.Remaining != nil {
			v.Remaining = *t.Remaining
		}
		writeJSON(w, http.StatusOK, v)
		return
	}
	fail(w, http.StatusServiceUnavailable, "The playground is not set up right now.")
}

func fail(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// recorder is the ResponseWriter for the in-process call to the proxy. It
// keeps at most limit bytes of the body.
type recorder struct {
	header    http.Header
	status    int
	body      bytes.Buffer
	limit     int
	truncated bool
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if room := r.limit - r.body.Len(); len(p) > room {
		r.body.Write(p[:max(room, 0)])
		r.truncated = true
		return len(p), nil // keep the proxy reading, so it settles normally
	}
	return r.body.Write(p)
}

// Flush lets the proxy flush; there is nothing to send early.
func (r *recorder) Flush() {}

// ParseConfig reads the playground settings from environment variables;
// ok is false when PLAYGROUND_KEY is not set (no playground).
func ParseConfig(getenv func(string) string) (cfg Config, ok bool, err error) {
	cfg.Key = getenv("PLAYGROUND_KEY")
	if cfg.Key == "" {
		return Config{}, false, nil
	}
	cfg.Model = getenv("PLAYGROUND_MODEL")
	if cfg.Model == "" {
		cfg.Model = "demo"
	}
	cfg.ReasoningEffort = getenv("PLAYGROUND_REASONING_EFFORT")
	if raw := getenv("PLAYGROUND_MAX_ANSWER_TOKENS"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 1 {
			return Config{}, false, fmt.Errorf("PLAYGROUND_MAX_ANSWER_TOKENS must be a whole number above 0, got %q", raw)
		}
		cfg.MaxAnswerTokens = n
	}
	return cfg, true, nil
}
