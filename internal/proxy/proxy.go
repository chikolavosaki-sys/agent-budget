package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
	"github.com/chikolavosaki-sys/agent-budget/internal/telemetry"
)

// maxBodyBytes is the largest non-streaming response body we read into memory
// to count tokens. Bigger bodies are still forwarded; their usage is unknown,
// so the whole reservation is charged (fail closed).
const maxBodyBytes = 10 << 20 // 10 MiB

// maxRequestBytes is the largest request body we accept. We must read the
// whole request to see whether it asks for streaming.
const maxRequestBytes = 32 << 20 // 32 MiB

// Identifier finds the agent that owns a virtual key.
// *agents.Registry implements it. Implementations must be safe for concurrent use.
type Identifier interface {
	Lookup(key string) (agents.Agent, bool)
}

// Budget holds tokens for a request before it is sent and charges the real
// tokens afterwards, so parallel requests cannot overshoot a budget (D-010).
// *meter.Meter implements it. Implementations must be safe for concurrent use.
type Budget interface {
	// Reserve holds input + up to maxOutput tokens for the agent and its team.
	// The granted answer size is Reservation.MaxOutput. Errors wrap
	// meter.ErrOverBudget, meter.ErrUnknownAgent, meter.ErrNoBudget or
	// meter.ErrStoreUnavailable.
	Reserve(ctx context.Context, agent string, input, maxOutput int64) (*meter.Reservation, error)
	// Settle frees the reservation and charges the real tokens.
	Settle(ctx context.Context, r *meter.Reservation, actual int64) error
}

// DefaultMaxTokens is the answer size reserved when a request sets no cap.
const DefaultMaxTokens = 4096

// DefaultBodyReadTimeout is how long a client may take to send its request
// body. Without it, a client that sends a byte now and then (slowloris)
// would hold a request open forever.
const DefaultBodyReadTimeout = 60 * time.Second

// settleTimeout bounds how long ending a reservation may take.
const settleTimeout = 5 * time.Second

// Telemetry explains spend (dashboards); it never blocks a request.
// *telemetry.Metrics implements it. Implementations must be safe for
// concurrent use.
type Telemetry interface {
	// Tokens adds the tokens of one finished request.
	Tokens(ctx context.Context, c telemetry.Call, input, output int)
	// Blocked counts one request refused because a budget was used up.
	Blocked(ctx context.Context, c telemetry.Call)
}

// Options configures a Proxy. With Agents and Budget nil, the proxy runs in
// watch-only mode: no keys are checked, the agent's Authorization header is
// passed through, and nothing is blocked — usage is only logged.
type Options struct {
	Logger *slog.Logger
	Agents Identifier // who is calling (from the virtual key)
	Budget Budget     // may they spend more
	// UpstreamKey is sent to the provider as "Authorization: Bearer <key>"
	// in place of the agent's virtual key. Empty = send no Authorization
	// (fine for local providers like Ollama).
	UpstreamKey string
	Telemetry   Telemetry    // nil = off
	Tracer      trace.Tracer // one span per LLM call; nil = off
	// DefaultMaxTokens caps the answer of requests that set no cap of their
	// own (0 = DefaultMaxTokens). It is also shortened to fit the budget.
	DefaultMaxTokens int64
	// BodyReadTimeout limits how long reading the request body may take
	// (0 = DefaultBodyReadTimeout). It does not limit the LLM call.
	BodyReadTimeout time.Duration
}

// Proxy sits between an agent and an LLM provider. It finds out which agent is
// calling, checks the budgets, forwards the request, and counts the tokens in
// the response.
type Proxy struct {
	rp          *httputil.ReverseProxy
	logger      *slog.Logger
	agents      Identifier
	budget      Budget
	upstreamKey string
	telemetry   Telemetry
	tracer      trace.Tracer
	defaultMax  int64
	bodyTimeout time.Duration
}

// New returns a Proxy that sends all requests to upstream
// (for example http://localhost:11434 or https://api.openai.com).
// Agents and Budget must both be set, or both be nil (watch-only mode).
func New(upstream *url.URL, opts Options) (*Proxy, error) {
	if (opts.Agents == nil) != (opts.Budget == nil) {
		return nil, errors.New("proxy: Agents and Budget must both be set or both be nil")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Tracer == nil {
		opts.Tracer = noop.NewTracerProvider().Tracer("")
	}
	if opts.DefaultMaxTokens <= 0 {
		opts.DefaultMaxTokens = DefaultMaxTokens
	}
	if opts.BodyReadTimeout <= 0 {
		opts.BodyReadTimeout = DefaultBodyReadTimeout
	}
	p := &Proxy{
		logger:      opts.Logger,
		agents:      opts.Agents,
		budget:      opts.Budget,
		upstreamKey: opts.UpstreamKey,
		telemetry:   opts.Telemetry,
		tracer:      opts.Tracer,
		defaultMax:  opts.DefaultMaxTokens,
		bodyTimeout: opts.BodyReadTimeout,
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			// Point the request at the provider: scheme, host and path prefix.
			r.SetURL(upstream)
			// Remove the agent's Accept-Encoding. Go's HTTP client then asks the
			// provider for gzip itself and unzips it for us, so we always get
			// plain JSON to read tokens from.
			r.Out.Header.Del("Accept-Encoding")
			// Swap the agent's virtual key for the real provider key. The
			// agent never sees the real key; the provider never sees ours.
			if p.agents != nil {
				r.Out.Header.Del("Authorization")
				if p.upstreamKey != "" {
					r.Out.Header.Set("Authorization", "Bearer "+p.upstreamKey)
				}
			}
		},
		ModifyResponse: p.recordUsage,
		ErrorHandler:   p.handleError,
	}
	return p, nil
}

// requestInfo travels with each request in its context, from ServeHTTP to
// recordUsage.
type requestInfo struct {
	agent     string // "" in watch-only mode
	team      string
	operation string // kind of LLM call, see operation()
	start     time.Time
	stream    bool
	outcome   *outcome // filled in while the answer comes back
}

// outcome records how a call ended, so the reservation can be settled with
// the right charge. It is only touched by the goroutine serving the request.
type outcome struct {
	tokens int64 // real input + output tokens, from the usage
	known  bool  // the usage was read
	failed bool  // the provider answered 4xx/5xx, or could not be reached
}

// charge is what Settle charges for the call.
func (o *outcome) charge(r *meter.Reservation) int64 {
	switch {
	case o.known:
		return o.tokens // what the provider reported
	case o.failed:
		return 0 // providers do not bill failed calls
	default:
		// The usage never arrived (broken stream, the agent hung up, answer
		// too big to read): fail closed and charge everything reserved.
		return r.Tokens()
	}
}

type requestInfoKey struct{}

// ServeHTTP implements http.Handler. It is the "gate": who are you, may you
// spend more — and only then forward.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	info := requestInfo{operation: operation(r.URL.Path), outcome: &outcome{}}

	if p.agents != nil {
		agent, ok := p.agents.Lookup(bearerToken(r.Header.Get("Authorization")))
		if !ok {
			// Never log the key itself — not even a wrong one.
			p.logger.WarnContext(r.Context(), "request rejected: missing or unknown virtual key",
				slog.String("path", r.URL.Path))
			writeError(w, http.StatusUnauthorized, "invalid_api_key", "missing or unknown virtual key")
			return
		}
		info.agent, info.team = agent.Name, agent.Team
	}

	q, ok := p.readRequest(w, r)
	if !ok {
		return
	}

	if p.budget != nil {
		res, ok := p.reserve(w, r, info, q)
		if !ok {
			return
		}
		// Runs on every path from here on, so a reservation never leaks.
		defer func() { p.settle(r.Context(), info, res, info.outcome.charge(res)) }()
	}

	body, err := q.encode()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	if len(body) == 0 {
		r.Body = http.NoBody
	}
	r.Header.Del("Content-Length") // the transport sets it from r.ContentLength

	info.start, info.stream = time.Now(), q.stream
	// Requests refused above get no span: no LLM call was made.
	ctx, span := telemetry.StartInference(r.Context(), p.tracer,
		telemetry.Call{Agent: info.agent, Team: info.team, Operation: info.operation}, q.stream)
	// rp.ServeHTTP returns only after the whole answer, stream included, was
	// copied to the agent, so the span covers the full call.
	defer span.End()
	ctx = context.WithValue(ctx, requestInfoKey{}, info)
	p.rp.ServeHTTP(w, r.WithContext(ctx))
}

// readRequest reads and parses the request body. It returns ok=false after
// writing an error response.
func (p *Proxy) readRequest(w http.ResponseWriter, r *http.Request) (*llmRequest, bool) {
	// The deadline covers reading the body only and is removed right after,
	// so it never limits the LLM call (net/http also clears it once the body
	// is read to the end; we do not rely on that). Some ResponseWriters
	// cannot set deadlines; then the body has none.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(p.bodyTimeout))
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	// Close before removing the deadline: Close reads and drops what is left
	// of an unfinished body, which must not wait forever either.
	_ = r.Body.Close()
	_ = rc.SetReadDeadline(time.Time{})
	if errors.Is(err, os.ErrDeadlineExceeded) {
		writeError(w, http.StatusRequestTimeout, "request_timeout",
			fmt.Sprintf("request body not received within %s", p.bodyTimeout))
		return nil, false
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "could not read request body")
		return nil, false
	}
	if len(body) > maxRequestBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body is larger than %d bytes", maxRequestBytes))
		return nil, false
	}
	q, err := parseRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return nil, false
	}
	return q, true
}

// reserve holds the request's worst case in the agent's and team's budgets
// and shortens the answer cap to what is left (D-010). It returns ok=false
// after writing an error response; then nothing stays reserved.
func (p *Proxy) reserve(w http.ResponseWriter, r *http.Request, info requestInfo, q *llmRequest) (*meter.Reservation, bool) {
	perChoice, choices, err := q.askedOutput(info.operation, p.defaultMax)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return nil, false
	}
	res, err := p.budget.Reserve(r.Context(), info.agent, q.inputEstimate(), perChoice*choices)
	if err != nil {
		p.reject(w, r, info, err)
		return nil, false
	}
	if perChoice == 0 {
		return res, true // no answer to cap (embeddings, unknown operations)
	}
	granted := res.MaxOutput / choices
	if granted < 1 {
		p.settle(r.Context(), info, res, 0)
		p.reject(w, r, info, fmt.Errorf("agent %q: no tokens left for %d answers: %w",
			info.agent, choices, meter.ErrOverBudget))
		return nil, false
	}
	if granted < perChoice {
		p.logger.InfoContext(r.Context(), "answer limited to fit the budget",
			slog.String("agent", info.agent), slog.String("team", info.team),
			slog.Int64("asked", perChoice), slog.Int64("granted", granted))
	}
	q.setMaxOutput(info.operation, granted)
	return res, true
}

// settle ends a reservation. It runs after the answer was sent — perhaps
// after the agent hung up and its context was canceled — so it keeps the
// request's values but not its cancellation.
func (p *Proxy) settle(reqCtx context.Context, info requestInfo, res *meter.Reservation, actual int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), settleTimeout)
	defer cancel()
	err := p.budget.Settle(ctx, res, actual)
	switch {
	case err == nil:
	case errors.Is(err, meter.ErrReservationExpired):
		p.logger.WarnContext(ctx, "call outlived its reservation: the whole reservation was charged",
			slog.String("agent", info.agent), slog.String("team", info.team))
	default:
		p.logger.WarnContext(ctx, "could not settle reservation: it stays held until it expires, then is charged in full",
			slog.String("agent", info.agent), slog.String("team", info.team),
			slog.String("error", err.Error()))
	}
}

// operation names the kind of LLM call from its path. Unknown paths become
// "other": the agent controls the path, and every new label value would cost
// Prometheus memory.
func operation(path string) string {
	switch {
	case strings.HasSuffix(path, "/chat/completions"): // before /completions: it ends with it too
		return "chat"
	case strings.HasSuffix(path, "/completions"):
		return "text_completion"
	case strings.HasSuffix(path, "/embeddings"):
		return "embeddings"
	default:
		return "other"
	}
}

// writeError sends an error in the OpenAI error shape, which agent SDKs understand.
func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": message, "type": code, "code": code},
	})
}

// bearerToken returns the token from an "Authorization: Bearer <token>" header.
func bearerToken(header string) string {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// reject answers without contacting the provider: 429 if the agent or its team
// used up its budget, 503 if the budget state is unavailable, 403 otherwise. The body uses the OpenAI error shape so
// agent SDKs can show the message.
func (p *Proxy) reject(w http.ResponseWriter, r *http.Request, info requestInfo, err error) {
	if errors.Is(err, meter.ErrStoreUnavailable) {
		// Our counters are down, not the agent's budget: 503, not counted as
		// blocked. The details (addresses, causes) go only to our log.
		p.logger.ErrorContext(r.Context(), "budget store unavailable: request refused",
			slog.String("agent", info.agent), slog.String("team", info.team),
			slog.String("error", err.Error()))
		writeError(w, http.StatusServiceUnavailable, "budget_unavailable",
			"budget state is unavailable, try again later")
		return
	}
	status, code := http.StatusForbidden, "no_budget"
	if errors.Is(err, meter.ErrOverBudget) {
		status, code = http.StatusTooManyRequests, "budget_exceeded"
		if p.telemetry != nil {
			p.telemetry.Blocked(r.Context(), telemetry.Call{Agent: info.agent, Team: info.team})
		}
	}
	p.logger.WarnContext(r.Context(), "request blocked",
		slog.String("agent", info.agent), slog.String("team", info.team),
		slog.Int("status", status), slog.String("reason", err.Error()))
	writeError(w, status, code, err.Error())
}

// recordUsage runs after the provider answers and before the answer goes back
// to the agent. It reads the body, logs token usage, and puts the exact same
// bytes back so the agent sees no difference.
func (p *Proxy) recordUsage(resp *http.Response) error {
	ctx := resp.Request.Context()
	info, _ := ctx.Value(requestInfoKey{}).(requestInfo)
	attrs := []any{
		slog.String("method", resp.Request.Method),
		slog.String("path", resp.Request.URL.Path),
		slog.Int("status", resp.StatusCode),
		slog.Bool("stream", info.stream),
	}
	if info.agent != "" {
		attrs = append(attrs, slog.String("agent", info.agent), slog.String("team", info.team))
	}

	// Streaming answers (Server-Sent Events) arrive in many small pieces.
	// We pass every byte on immediately and count the usage chunk at the end.
	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType == "text/event-stream" {
		resp.Body = newUsageStreamReader(resp.Body, func(u Usage, found bool) {
			attrs = append(attrs, durationAttr(info))
			if !found {
				p.logger.WarnContext(ctx, "stream ended without usage: charging the reservation", attrs...)
				return
			}
			p.account(ctx, info, u, attrs)
		})
		return nil
	}
	attrs = append(attrs, durationAttr(info))

	orig := resp.Body
	body, err := io.ReadAll(io.LimitReader(orig, maxBodyBytes+1))
	if err != nil {
		_ = orig.Close()
		return fmt.Errorf("read upstream response: %w", err)
	}
	if len(body) > maxBodyBytes {
		// Too big to count: glue the part we read back onto the rest.
		resp.Body = readCloser{io.MultiReader(bytes.NewReader(body), orig), orig}
		p.logger.WarnContext(ctx, "response too large to read usage: charging the reservation", attrs...)
		return nil
	}
	_ = orig.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))

	if resp.StatusCode != http.StatusOK {
		info.outcome.failed = true
		telemetry.SpanError(ctx, strconv.Itoa(resp.StatusCode))
		p.logger.WarnContext(ctx, "llm request failed upstream", attrs...)
		return nil
	}

	usage, err := ParseUsage(body)
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
		p.logger.WarnContext(ctx, "could not read token usage: charging the reservation", attrs...)
		return nil
	}
	p.account(ctx, info, usage, attrs)
	return nil
}

// account records the real tokens for the reservation, reports them to
// telemetry, and writes the "llm request" log line.
func (p *Proxy) account(ctx context.Context, info requestInfo, u Usage, attrs []any) {
	info.outcome.tokens = int64(u.InputTokens) + int64(u.OutputTokens)
	info.outcome.known = true
	telemetry.SpanUsage(ctx, u.Model, u.InputTokens, u.OutputTokens)
	if p.telemetry != nil {
		p.telemetry.Tokens(ctx, telemetry.Call{
			Agent: info.agent, Team: info.team, Model: u.Model, Operation: info.operation,
		}, u.InputTokens, u.OutputTokens)
	}
	attrs = append(attrs,
		slog.String("model", u.Model),
		slog.Int("input_tokens", u.InputTokens),
		slog.Int("output_tokens", u.OutputTokens),
	)
	p.logger.InfoContext(ctx, "llm request", attrs...)
}

func durationAttr(info requestInfo) slog.Attr {
	if info.start.IsZero() {
		return slog.Attr{}
	}
	return slog.Int64("duration_ms", time.Since(info.start).Milliseconds())
}

// handleError answers 502 Bad Gateway when the provider cannot be reached.
func (p *Proxy) handleError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) {
		// The agent hung up; nobody is waiting for an answer.
		telemetry.SpanError(r.Context(), "canceled")
		return
	}
	telemetry.SpanError(r.Context(), "upstream_unreachable")
	if info, ok := r.Context().Value(requestInfoKey{}).(requestInfo); ok {
		info.outcome.failed = true // the provider never answered
	}
	p.logger.ErrorContext(r.Context(), "upstream unreachable",
		slog.String("path", r.URL.Path), slog.String("error", err.Error()))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(w, `{"error":{"message":"upstream LLM provider unreachable","type":"bad_gateway"}}`)
}

// readCloser joins a Reader with a separate Closer.
type readCloser struct {
	io.Reader
	io.Closer
}
