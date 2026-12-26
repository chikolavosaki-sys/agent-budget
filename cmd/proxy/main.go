// Command proxy runs the agent-budget proxy: it finds out which agent sends
// each LLM request, enforces the agent's and its team's token budgets, and
// forwards the request to the provider.
//
// Usage:
//
//	proxy          run the proxy
//	proxy keygen   print a new virtual key and the hash to put in the agents file
//
// Configuration (environment variables):
//
//	LISTEN_ADDR       address to listen on   (default ":8080")
//	UPSTREAM_URL      LLM provider base URL  (default "http://localhost:11434", Ollama)
//	UPSTREAM_API_KEY  real provider key, sent instead of the agent's virtual key
//	                  (empty = no Authorization sent, fine for Ollama / fakellm)
//	BUDGET_SOURCE     "kubernetes" = read teams, agents and key hashes from
//	                  TokenBudget objects and keep them in sync while running
//	                  (empty = use AGENTS_FILE)
//	AGENTS_FILE       JSON file with teams, agents and key hashes
//	                  (empty, and no BUDGET_SOURCE = watch-only: no keys checked,
//	                  nothing blocked)
//	BUDGET_STORE      "memory" (default): counters live in this process, lost
//	                  on restart; "valkey": counters live in Valkey, shared by
//	                  every proxy replica and kept across restarts
//	VALKEY_ADDR       Valkey host:port (needed with BUDGET_STORE=valkey); one
//	                  Valkey server, not a cluster
//	VALKEY_PASSWORD   Valkey password (optional; never logged)
//	RESERVATION_TTL   how long a reservation is held if it is never settled
//	                  (its proxy died); then it is charged in full
//	                  (default 15m)
//	LOG_FORMAT        "text" or "json"       (default "text")
//	DEFAULT_MAX_TOKENS answer cap reserved for requests that set none
//	                  (default 4096); like every cap, it is shortened to
//	                  what is left in the budget
//	PLAYGROUND_KEY    virtual key of the agent that answers the public demo page
//	                  at /playground/ (empty = no playground); needs budgets
//	PLAYGROUND_MODEL  model the playground asks (default "demo")
//	PLAYGROUND_MAX_ANSWER_TOKENS
//	                  answer cap per playground question, reasoning included
//	                  (default 800)
//	PLAYGROUND_REASONING_EFFORT
//	                  sent as reasoning_effort when set, e.g. "low"
//	OTEL_EXPORTER_OTLP_ENDPOINT
//	                  where to send traces over OTLP/HTTP, for example
//	                  http://jaeger:4318 (empty = no traces); the other
//	                  standard OTEL_* variables work too
//
// Endpoints besides the proxied API: GET /healthz (the process is alive),
// GET /readyz (503 until a budget config is loaded), GET /budgets (usage),
// GET /metrics (token counters for Prometheus), and with PLAYGROUND_KEY the
// public demo page at /playground/.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
	"github.com/chikolavosaki-sys/agent-budget/internal/playground"
	"github.com/chikolavosaki-sys/agent-budget/internal/proxy"
	"github.com/chikolavosaki-sys/agent-budget/internal/state"
	"github.com/chikolavosaki-sys/agent-budget/internal/telemetry"
)

// mode is where the proxy gets its teams, agents and budgets from.
type mode int

const (
	modeWatchOnly  mode = iota // no config: count tokens, check and block nothing
	modeFile                   // AGENTS_FILE, read once at start
	modeKubernetes             // TokenBudget objects, kept in sync while running
)

// chooseMode turns BUDGET_SOURCE and AGENTS_FILE into a mode. Setting both is
// an error: two sources of truth would silently disagree.
func chooseMode(budgetSource, agentsFile string) (mode, error) {
	switch budgetSource {
	case "kubernetes":
		if agentsFile != "" {
			return 0, errors.New("set BUDGET_SOURCE=kubernetes or AGENTS_FILE, not both")
		}
		return modeKubernetes, nil
	case "":
		if agentsFile == "" {
			return modeWatchOnly, nil
		}
		return modeFile, nil
	default:
		return 0, fmt.Errorf(`BUDGET_SOURCE must be "kubernetes" or empty, got %q`, budgetSource)
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "keygen" {
		keygen(os.Stdout)
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// keygen prints a fresh virtual key and its hash.
func keygen(w io.Writer) {
	key := agents.NewKey()
	_, _ = fmt.Fprintf(w, "key:        %s\n", key)
	_, _ = fmt.Fprintf(w, "key_sha256: %s\n\n", agents.HashKey(key))
	_, _ = fmt.Fprintln(w, "Give the key to the agent (it is shown only this once).")
	_, _ = fmt.Fprintln(w, "Put key_sha256 in the agents file.")
}

func run() error {
	logger := newLogger(os.Stdout, os.Getenv("LOG_FORMAT"))
	listenAddr := envOr("LISTEN_ADDR", ":8080")

	upstream, err := parseUpstream(envOr("UPSTREAM_URL", "http://localhost:11434"))
	if err != nil {
		return err
	}

	md, err := chooseMode(os.Getenv("BUDGET_SOURCE"), os.Getenv("AGENTS_FILE"))
	if err != nil {
		return err
	}
	storeCfg, err := parseStoreConfig(os.Getenv, md)
	if err != nil {
		return err
	}
	counter, closeStore, err := newMeter(storeCfg)
	if err != nil {
		return err
	}
	defer closeStore() // registered first, so it runs last: after every request has settled
	logger.Info("budget store", slog.String("kind", storeCfg.kind),
		slog.String("addr", storeCfg.addr), slog.Duration("reservation_ttl", storeCfg.holdTTL))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})

	metrics, metricsHandler, err := telemetry.NewMetrics()
	if err != nil {
		return err
	}
	mux.Handle("GET /metrics", metricsHandler)

	// Errors while sending traces go to our log instead of stderr. Sending
	// happens in the background, so these never fail a request.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		logger.Warn("telemetry export failed", slog.String("error", err.Error()))
	}))
	tracer, shutdownTracing, err := telemetry.NewTracing(context.Background())
	if err != nil {
		return err
	}
	logger.Info("tracing", slog.Bool("enabled", telemetry.TracingEnabled()))

	defaultMax, err := parseDefaultMaxTokens(os.Getenv("DEFAULT_MAX_TOKENS"))
	if err != nil {
		return err
	}
	opts := proxy.Options{
		Logger: logger, UpstreamKey: os.Getenv("UPSTREAM_API_KEY"),
		Telemetry: metrics, Tracer: tracer, DefaultMaxTokens: defaultMax,
	}
	ready := func() bool { return true } // file and watch-only modes are ready at once
	var mgr manager.Manager              // set only in Kubernetes mode
	var live *state.State                // the enforced budgets; nil in watch-only mode

	switch md {
	case modeWatchOnly:
		logger.Warn("no AGENTS_FILE and no BUDGET_SOURCE: watch-only mode, no keys checked, no request blocked")
		mux.HandleFunc("GET /budgets", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"watch-only mode: no budgets configured"}}`+"\n")
		})

	case modeFile:
		path := os.Getenv("AGENTS_FILE")
		f, err := agents.ReadFile(path)
		if err != nil {
			return err
		}
		live = state.NewWithMeter(counter)
		if err := live.Apply(f); err != nil {
			return fmt.Errorf("agents file %s: %w", path, err)
		}
		opts.Agents, opts.Budget = live, live
		mux.Handle("GET /budgets", budgetsHandler(live))
		logger.Info("agents loaded",
			"teams", len(f.Teams), "agents", len(f.Agents),
			"upstream_key_set", opts.UpstreamKey != "")

	case modeKubernetes:
		// Starts empty: every key gets 401 (fail closed) and /readyz says 503
		// until the controller has applied the TokenBudgets once.
		live = state.NewWithMeter(counter)
		if mgr, err = newKubernetesManager(logger, live); err != nil {
			return err
		}
		opts.Agents, opts.Budget = live, live
		ready = live.Ready
		mux.Handle("GET /budgets", budgetsHandler(live))
		logger.Info("budgets come from TokenBudget objects in Kubernetes",
			"upstream_key_set", opts.UpstreamKey != "")
	}
	mux.Handle("GET /readyz", readyHandler(ready))

	p, err := proxy.New(upstream, opts)
	if err != nil {
		return err
	}
	mux.Handle("/", p)
	pg, err := newPlayground(os.Getenv, md, p, live, logger)
	if err != nil {
		return err
	}
	if pg != nil {
		mux.Handle("/playground", pg)
		mux.Handle("/playground/", pg)
	}

	srv := newHTTPServer(listenAddr, mux)

	// ctx is cancelled when you press Ctrl+C (SIGINT) or Kubernetes stops the pod (SIGTERM).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Charge reservations whose proxy died (see RESERVATION_TTL).
	sweeperDone := make(chan struct{})
	go func() {
		defer close(sweeperDone)
		runSweeper(ctx, counter, sweepEvery, logger)
	}()

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("proxy listening", "addr", listenAddr, "upstream", upstream.Redacted())
		serveErr <- srv.ListenAndServe()
	}()

	// In Kubernetes mode the controller runs in this same process, next to the
	// HTTP server, so both use the same State: one set of limits and counters.
	mgrErr := make(chan error, 1)
	mgrRunning := mgr != nil
	if mgrRunning {
		go func() { mgrErr <- mgr.Start(ctx) }()
	}

	// Wait until something ends: a signal, the server, or the controller.
	var runErr error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = fmt.Errorf("serve: %w", err)
		}
	case err := <-mgrErr:
		// The manager only returns early when something is broken. Without it
		// the budgets would silently stop following the cluster, so we stop
		// the whole proxy and let Kubernetes restart the pod.
		mgrRunning = false
		if err == nil {
			err = errors.New("stopped unexpectedly")
		}
		runErr = fmt.Errorf("controller: %w", err)
	}
	stop() // cancels ctx, which also tells the manager to stop

	// Graceful shutdown: stop taking new requests, let running ones finish.
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("shutdown: %w", err))
	}
	if mgrRunning {
		if err := <-mgrErr; err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("controller: %w", err))
		}
	}
	<-sweeperDone // ctx is cancelled, so it stops; then closeStore may run
	// Send the spans still waiting in the queue. If the collector is down we
	// give up after 5 s: losing a few traces must not block the shutdown.
	tracingCtx, cancelTracing := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelTracing()
	if err := shutdownTracing(tracingCtx); err != nil {
		logger.Warn("could not send the last traces", slog.String("error", err.Error()))
	}
	return runErr
}

// readyHandler answers Kubernetes' readiness probe: 503 until the proxy has a
// budget config, so no traffic is sent to a pod that would refuse every key.
func readyHandler(ready func() bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "not ready: no budget config loaded yet\n")
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
}

// budgetsHandler shows every team's and agent's live usage as JSON.
func budgetsHandler(s *state.State) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snap, err := s.Snapshot(r.Context())
		if err != nil {
			http.Error(w, "budget state is unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(snap)
	})
}

// newPlayground returns the public demo page when PLAYGROUND_KEY is set
// (D-015), or nil. Its questions go through api, the proxy, like any agent's.
func newPlayground(getenv func(string) string, md mode, api http.Handler, live *state.State, logger *slog.Logger) (http.Handler, error) {
	cfg, ok, err := playground.ParseConfig(getenv)
	if err != nil || !ok {
		return nil, err
	}
	if md == modeWatchOnly || live == nil {
		return nil, errors.New("PLAYGROUND_KEY needs budgets: set AGENTS_FILE or BUDGET_SOURCE=kubernetes too")
	}
	h, err := playground.New(cfg, api, live, logger)
	if err != nil {
		return nil, err
	}
	logger.Info("playground on /playground/", slog.String("model", cfg.Model),
		slog.Int64("max_answer_tokens", h.MaxAnswerTokens()))
	return h, nil
}

// parseDefaultMaxTokens reads DEFAULT_MAX_TOKENS; empty means the default.
func parseDefaultMaxTokens(raw string) (int64, error) {
	if raw == "" {
		return proxy.DefaultMaxTokens, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("DEFAULT_MAX_TOKENS must be a whole number above 0, got %q", raw)
	}
	return n, nil
}

func parseUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse UPSTREAM_URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("UPSTREAM_URL must look like http://host:port, got %q", raw)
	}
	return u, nil
}

func newLogger(w io.Writer, format string) *slog.Logger {
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, nil))
	}
	return slog.New(slog.NewTextHandler(w, nil))
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// newHTTPServer returns the proxy's HTTP server. Slow or idle clients cannot
// hold a connection forever: headers must arrive within 10 s (the body has
// its own limit, proxy.DefaultBodyReadTimeout) and a kept-alive connection
// with no request is closed after 2 minutes. There is no WriteTimeout: LLM
// answers can legitimately take minutes.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}
