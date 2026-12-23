package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
)

// capturingProvider answers like fakeAnswer and keeps the last request body.
type capturingProvider struct {
	mu   sync.Mutex
	last map[string]any
}

func (c *capturingProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	c.mu.Lock()
	c.last = body
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, fakeAnswer)
}

func (c *capturingProvider) lastBody() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// post sends body to path as agent key and returns the status code.
func post(t *testing.T, proxyURL, path, key, body string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxyURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// waitSettled waits until nothing is reserved any more: Settle runs when the
// proxy's handler returns, a moment after the agent has its answer.
func waitSettled(t *testing.T, m *meter.Meter) meter.Snapshot {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s := snapshot(t, m)
		held := int64(0)
		for _, u := range append(s.Teams, s.Agents...) {
			held += u.Reserved
		}
		if held == 0 {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("reservations never settled (leak): %d tokens still held", held)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// bot has 50 tokens of its own. A chat body with "hi" is estimated at 2
// prompt tokens ("user" + "hi" = 6 bytes, /4 rounded up), so 48 are left for
// the answer.
func TestAnswerCapWritten(t *testing.T) {
	const chat, completions, embeddings = "/v1/chat/completions", "/v1/completions", "/v1/embeddings"
	msgs := `"messages":[{"role":"user","content":"hi"}]`
	tests := []struct {
		name       string
		path       string
		body       string
		defaultMax int64
		wantStatus int
		want       map[string]float64 // fields the provider must receive
		absent     []string           // fields the provider must not receive
	}{
		{name: "no cap: the default is shortened to the budget", path: chat, body: `{` + msgs + `}`,
			want: map[string]float64{"max_completion_tokens": 48}, absent: []string{"max_tokens"}},
		{name: "a small default fits as it is", path: chat, body: `{` + msgs + `}`, defaultMax: 5,
			want: map[string]float64{"max_completion_tokens": 5}},
		{name: "max_tokens that fits is kept", path: chat, body: `{"max_tokens":10,` + msgs + `}`,
			want: map[string]float64{"max_tokens": 10}, absent: []string{"max_completion_tokens"}},
		{name: "max_tokens too big is shortened", path: chat, body: `{"max_tokens":1000,` + msgs + `}`,
			want: map[string]float64{"max_tokens": 48}},
		{name: "both fields are shortened", path: chat, body: `{"max_tokens":1000,"max_completion_tokens":1000,` + msgs + `}`,
			want: map[string]float64{"max_tokens": 48, "max_completion_tokens": 48}},
		{name: "zero counts as no cap", path: chat, body: `{"max_completion_tokens":0,` + msgs + `}`,
			want: map[string]float64{"max_completion_tokens": 48}},
		{name: "negative counts as no cap", path: chat, body: `{"max_tokens":-5,` + msgs + `}`,
			want: map[string]float64{"max_tokens": 48}},
		{name: "null counts as no cap", path: chat, body: `{"max_tokens":null,` + msgs + `}`,
			want: map[string]float64{"max_tokens": 48}},
		{name: "huge cap does not overflow", path: chat, body: `{"max_tokens":99999999999,` + msgs + `}`,
			want: map[string]float64{"max_tokens": 48}},
		{name: "n answers share the room", path: chat, body: `{"n":3,"max_tokens":1000,` + msgs + `}`,
			want: map[string]float64{"max_tokens": 16, "n": 3}},
		{name: "completions use max_tokens", path: completions, body: `{"prompt":"hi"}`,
			want: map[string]float64{"max_tokens": 49}, absent: []string{"max_completion_tokens"}},
		{name: "embeddings get no cap", path: embeddings, body: `{"input":"hi"}`,
			absent: []string{"max_tokens", "max_completion_tokens"}},
		{name: "128 answers do not fit", path: chat, body: `{"n":128,` + msgs + `}`, wantStatus: http.StatusTooManyRequests},
		{name: "more than 128 answers", path: chat, body: `{"n":129,` + msgs + `}`, wantStatus: http.StatusBadRequest},
		{name: "cap that is not a number", path: chat, body: `{"max_tokens":"lots",` + msgs + `}`, wantStatus: http.StatusBadRequest},
		{name: "cap beyond int64", path: chat, body: `{"max_tokens":99999999999999999999,` + msgs + `}`, wantStatus: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &capturingProvider{}
			opts, m := budgetSetup(t)
			opts.DefaultMaxTokens = tt.defaultMax
			proxyURL, _ := newTestProxyWithOptions(t, provider.ServeHTTP, opts)

			wantStatus := cmpOr(tt.wantStatus, http.StatusOK)
			if got := post(t, proxyURL, tt.path, keyBot, tt.body); got != wantStatus {
				t.Fatalf("status %d, want %d", got, wantStatus)
			}
			waitSettled(t, m)
			got := provider.lastBody()
			if wantStatus != http.StatusOK {
				if got != nil {
					t.Errorf("a refused request reached the provider: %v", got)
				}
				return
			}
			for field, want := range tt.want {
				if got[field] != want {
					t.Errorf("%s = %v, want %v (body %v)", field, got[field], want, got)
				}
			}
			for _, field := range tt.absent {
				if _, ok := got[field]; ok {
					t.Errorf("%s should not be sent, body %v", field, got)
				}
			}
		})
	}
}

func cmpOr(v, fallback int) int {
	if v == 0 {
		return fallback
	}
	return v
}

func TestInputEstimate(t *testing.T) {
	for body, want := range map[string]int64{
		`{"messages":[{"role":"user","content":"hi"}]}`:                                2, // "user"+"hi" = 6 bytes
		`{"messages":[{"role":"user","content":[{"type":"text","text":"12345678"}]}]}`: 4, // "user"+"text"+"12345678" = 16 bytes
		`{"prompt":["abcd","efgh"]}`:                                                   2,
		`{"input":"abcd"}`:                                                             1,
		`{"model":"a-very-long-name"}`:                                                 0, // only prompt text counts
		`not json`:                                                                     0,
	} {
		q, err := parseRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if got := q.inputEstimate(); got != want {
			t.Errorf("inputEstimate(%s) = %d, want %d", body, got, want)
		}
	}
}

// TestHardLimitUnderParallelLoad: many requests at once through the real
// proxy, and a provider that uses every answer token it is allowed. With the
// old soft limit this overshot the budget; now it must not.
func TestHardLimitUnderParallelLoad(t *testing.T) {
	provider := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MaxTokens           int `json:"max_tokens"`
			MaxCompletionTokens int `json:"max_completion_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		time.Sleep(time.Millisecond) // let requests overlap
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"model":"m","usage":{"prompt_tokens":2,"completion_tokens":%d}}`,
			max(req.MaxTokens, req.MaxCompletionTokens)) // uses every token it may
	})
	opts, m := budgetSetup(t) // team pay: 100; bot: 50 of its own; helper: none
	proxyURL, _ := newTestProxyWithOptions(t, provider, opts)

	var allowed, blocked atomic.Int32
	var wg sync.WaitGroup
	for i := range 40 {
		key := keyHelper
		if i%2 == 0 {
			key = keyBot
		}
		wg.Go(func() {
			for range 3 {
				// A small cap lets many requests run at once; without one, the
				// first request would hold all that is left (option B).
				switch post(t, proxyURL, "/v1/chat/completions", key, `{"max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`) {
				case http.StatusOK:
					allowed.Add(1)
				case http.StatusTooManyRequests:
					blocked.Add(1)
				default:
					t.Error("unexpected status")
				}
			}
		})
	}
	wg.Wait()

	s := waitSettled(t, m)
	pay, bot := find(s.Teams, "pay"), find(s.Agents, "bot")
	t.Logf("allowed %d, blocked %d; team used %d of 100, bot used %d of 50", allowed.Load(), blocked.Load(), pay.Used, bot.Used)
	if pay.Used > 100 || bot.Used > 50 {
		t.Errorf("overshoot: team used %d of 100, bot used %d of 50", pay.Used, bot.Used)
	}
	if pay.Used < 98 { // a request needs 2 + 1 tokens, so at most 2 can stay unused
		t.Errorf("team used only %d of 100: requests were refused while tokens were left", pay.Used)
	}
}

func find(us []meter.Usage, name string) meter.Usage {
	for _, u := range us {
		if u.Name == name {
			return u
		}
	}
	return meter.Usage{}
}

// TestSettleOnEveryPath: however a call ends, its reservation is released and
// the right amount is charged. postChat's prompt is estimated at 6 tokens, so
// bot (50) reserves 6 + 44 = 50.
func TestSettleOnEveryPath(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL, _ := url.Parse(dead.URL)
	dead.Close()

	brokenStream := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // the connection breaks before the usage chunk
	}
	providerGotIt := make(chan struct{}, 1)
	hangs := func(_ http.ResponseWriter, r *http.Request) {
		// Read the body first: Go's server notices a closed connection (and
		// cancels r.Context()) only once the request body has been read.
		_, _ = io.Copy(io.Discard, r.Body)
		providerGotIt <- struct{}{}
		<-r.Context().Done() // never answers; ends when the proxy gives up
	}

	tests := []struct {
		name     string
		start    func(t *testing.T, opts Options) string
		call     func(t *testing.T, proxyURL string)
		wantUsed int64
	}{
		{
			name:     "answer with usage: the real tokens",
			start:    withProvider((&countingProvider{response: fakeAnswer}).ServeHTTP),
			wantUsed: tokensPerCall,
		},
		{
			name:     "provider error: nothing",
			start:    withProvider((&countingProvider{status: http.StatusInternalServerError, response: `{}`}).ServeHTTP),
			wantUsed: 0,
		},
		{
			name:     "provider unreachable: nothing",
			start:    func(t *testing.T, opts Options) string { return startProxy(t, deadURL, opts) },
			wantUsed: 0,
		},
		{
			name:  "stream breaks before the usage: everything reserved",
			start: withProvider(brokenStream),
			call: func(t *testing.T, proxyURL string) {
				post(t, proxyURL, "/v1/chat/completions", keyBot, streamRequest)
			},
			wantUsed: 50,
		},
		{
			name:  "agent hangs up: everything reserved",
			start: withProvider(hangs),
			call: func(t *testing.T, proxyURL string) {
				ctx, cancel := context.WithCancel(t.Context())
				go func() { <-providerGotIt; cancel() }()
				req, _ := http.NewRequestWithContext(ctx, http.MethodPost, proxyURL+"/v1/chat/completions",
					strings.NewReader(`{"messages":[{"role":"user","content":"SECRET_PROMPT_TEXT"}]}`))
				req.Header.Set("Authorization", "Bearer "+keyBot)
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_ = resp.Body.Close()
				}
			},
			wantUsed: 50,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, m := budgetSetup(t)
			proxyURL := tt.start(t, opts)
			if tt.call != nil {
				tt.call(t, proxyURL)
			} else {
				postChat(t, proxyURL, bearer(keyBot))
			}
			s := waitSettled(t, m)
			if got := find(s.Agents, "bot").Used; got != tt.wantUsed {
				t.Errorf("bot used %d, want %d", got, tt.wantUsed)
			}
			if got := find(s.Teams, "pay").Used; got != tt.wantUsed {
				t.Errorf("team used %d, want %d", got, tt.wantUsed)
			}
		})
	}
}

func withProvider(h http.HandlerFunc) func(*testing.T, Options) string {
	return func(t *testing.T, opts Options) string {
		u, _ := newTestProxyWithOptions(t, h, opts)
		return u
	}
}
