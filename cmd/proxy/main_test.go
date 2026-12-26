package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
	"github.com/chikolavosaki-sys/agent-budget/internal/state"
)

func TestChooseMode(t *testing.T) {
	tests := []struct {
		name         string
		budgetSource string
		agentsFile   string
		want         mode
		wantErr      bool
	}{
		{name: "nothing set: watch-only", want: modeWatchOnly},
		{name: "agents file", agentsFile: "agents.json", want: modeFile},
		{name: "kubernetes", budgetSource: "kubernetes", want: modeKubernetes},
		{name: "both set is an error", budgetSource: "kubernetes", agentsFile: "agents.json", wantErr: true},
		{name: "unknown source is an error", budgetSource: "redis", wantErr: true},
		{name: "values are case-sensitive", budgetSource: "Kubernetes", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := chooseMode(tt.budgetSource, tt.agentsFile)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("mode = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestReadyHandler(t *testing.T) {
	for _, tt := range []struct {
		ready bool
		want  int
	}{
		{ready: false, want: http.StatusServiceUnavailable},
		{ready: true, want: http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		readyHandler(func() bool { return tt.ready }).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != tt.want {
			t.Errorf("ready=%v: status %d, want %d", tt.ready, rec.Code, tt.want)
		}
	}
}

func TestParseDefaultMaxTokens(t *testing.T) {
	for raw, want := range map[string]int64{"": 4096, "1": 1, "8192": 8192} {
		if got, err := parseDefaultMaxTokens(raw); err != nil || got != want {
			t.Errorf("parseDefaultMaxTokens(%q) = %d, %v; want %d", raw, got, err, want)
		}
	}
	for _, raw := range []string{"0", "-5", "abc", "1.5", "99999999999999999999"} {
		if _, err := parseDefaultMaxTokens(raw); err == nil {
			t.Errorf("parseDefaultMaxTokens(%q) should fail", raw)
		}
	}
}

func TestParseStoreConfig(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		md      mode
		want    storeConfig
		wantErr string
	}{
		{name: "default is memory", md: modeFile,
			want: storeConfig{kind: "memory", holdTTL: meter.DefaultHoldTTL}},
		{name: "valkey with address and TTL", md: modeKubernetes,
			env:  map[string]string{"BUDGET_STORE": "valkey", "VALKEY_ADDR": "valkey:6379", "VALKEY_PASSWORD": "pw", "RESERVATION_TTL": "10m"},
			want: storeConfig{kind: "valkey", addr: "valkey:6379", password: "pw", holdTTL: 10 * time.Minute}},
		{name: "valkey without address", md: modeFile, env: map[string]string{"BUDGET_STORE": "valkey"}, wantErr: "VALKEY_ADDR"},
		{name: "valkey without budgets", md: modeWatchOnly,
			env: map[string]string{"BUDGET_STORE": "valkey", "VALKEY_ADDR": "x:1"}, wantErr: "needs budgets"},
		{name: "unknown store", md: modeFile, env: map[string]string{"BUDGET_STORE": "redis"}, wantErr: "BUDGET_STORE"},
		{name: "TTL not a duration", md: modeFile, env: map[string]string{"RESERVATION_TTL": "abc"}, wantErr: "RESERVATION_TTL"},
		{name: "TTL zero", md: modeFile, env: map[string]string{"RESERVATION_TTL": "0s"}, wantErr: "RESERVATION_TTL"},
		{name: "TTL negative", md: modeFile, env: map[string]string{"RESERVATION_TTL": "-1m"}, wantErr: "RESERVATION_TTL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseStoreConfig(func(k string) string { return tt.env[k] }, tt.md)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to mention %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("got %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

// The sweeper charges a reservation whose call never ended, and stops when
// its context ends.
func TestRunSweeper(t *testing.T) {
	m, err := meter.NewWithStore(meter.Config{
		Teams:  map[string]int64{"pay": 100},
		Agents: map[string]meter.AgentBudget{"bot": {Team: "pay"}},
	}, meter.NewMemoryStore(), 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Reserve(t.Context(), "bot", 5, 10); err != nil { // never settled: its proxy "died"
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runSweeper(ctx, m, 5*time.Millisecond, slog.New(slog.DiscardHandler))
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		s, err := m.Snapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if pay := s.Teams[0]; pay.Reserved == 0 && pay.Used == 15 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the reservation was never swept: %+v", s.Teams[0])
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("runSweeper did not stop when its context ended")
	}
}

func TestClosed(t *testing.T) {
	ch := make(chan struct{})
	isLeader := closed(ch)
	if isLeader() {
		t.Error("leader before the channel was closed")
	}
	close(ch)
	for range 2 { // asking again must not block or change the answer
		if !isLeader() {
			t.Error("not leader after the channel was closed")
		}
	}
}

func TestNewHTTPServerLimitsSlowAndIdleClients(t *testing.T) {
	srv := newHTTPServer(":0", http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 {
		t.Error("no ReadHeaderTimeout: a client sending headers slowly holds a connection forever")
	}
	if srv.IdleTimeout <= 0 {
		t.Error("no IdleTimeout: idle kept-alive connections are never closed")
	}
	if srv.WriteTimeout != 0 || srv.ReadTimeout != 0 {
		t.Errorf("WriteTimeout %s / ReadTimeout %s would cut off long LLM answers", srv.WriteTimeout, srv.ReadTimeout)
	}
}

func TestNewPlayground(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	api := http.NotFoundHandler()
	logger := slog.New(slog.DiscardHandler)

	if h, err := newPlayground(env(nil), modeFile, api, state.New(), logger); h != nil || err != nil {
		t.Errorf("no PLAYGROUND_KEY: %v, %v; want no playground and no error", h, err)
	}
	if _, err := newPlayground(env(map[string]string{"PLAYGROUND_KEY": "k"}), modeWatchOnly, api, nil, logger); err == nil {
		t.Error("a playground without budgets must refuse to start")
	}
	if _, err := newPlayground(env(map[string]string{"PLAYGROUND_KEY": "k", "PLAYGROUND_MAX_ANSWER_TOKENS": "x"}), modeFile, api, state.New(), logger); err == nil {
		t.Error("a bad PLAYGROUND_MAX_ANSWER_TOKENS must refuse to start")
	}
	h, err := newPlayground(env(map[string]string{"PLAYGROUND_KEY": "k"}), modeKubernetes, api, state.New(), logger)
	if err != nil || h == nil {
		t.Fatalf("newPlayground = %v, %v", h, err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/playground/", nil))
	if w.Code != http.StatusOK {
		t.Errorf("GET /playground/: %d", w.Code)
	}
}
