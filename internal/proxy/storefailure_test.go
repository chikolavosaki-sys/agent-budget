package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
	"github.com/chikolavosaki-sys/agent-budget/internal/telemetry"
)

// downBudget is a budget whose store cannot be reached.
type downBudget struct{}

func (downBudget) Reserve(_ context.Context, agent string, _, _ int64) (*meter.Reservation, error) {
	return nil, fmt.Errorf("agent %q: %w: %w", agent, meter.ErrStoreUnavailable,
		errors.New("dial tcp 10.0.0.7:6379: connection refused"))
}

func (downBudget) Settle(context.Context, *meter.Reservation, int64) error { return nil }

// blockCounter counts Blocked calls; tokens are ignored.
type blockCounter struct{ blocked int }

func (*blockCounter) Tokens(context.Context, telemetry.Call, int, int) {}
func (b *blockCounter) Blocked(context.Context, telemetry.Call)        { b.blocked++ }

// When the budget state is unknown the proxy fails closed: 503, the LLM is not
// called, it is not counted as a budget block, and the cause (which may hold
// internal addresses) stays in our log, not in the agent's answer.
func TestStoreUnavailableFailsClosed(t *testing.T) {
	provider := &countingProvider{response: fakeAnswer}
	opts, _ := budgetSetup(t)
	opts.Budget = downBudget{}
	metrics := &blockCounter{}
	opts.Telemetry = metrics
	proxyURL, logs := newTestProxyWithOptions(t, provider.ServeHTTP, opts)

	status, body := postChat(t, proxyURL, bearer(keyBot))
	if status != http.StatusServiceUnavailable || !strings.Contains(body, `"budget_unavailable"`) {
		t.Errorf("got %d %s, want 503 budget_unavailable", status, body)
	}
	if strings.Contains(body, "10.0.0.7") {
		t.Errorf("the agent's answer shows an internal address: %s", body)
	}
	if !strings.Contains(logs.String(), "10.0.0.7") {
		t.Errorf("the cause is missing from the log:\n%s", logs)
	}
	if n := provider.calls.Load(); n != 0 {
		t.Errorf("provider called %d times, want 0", n)
	}
	if metrics.blocked != 0 {
		t.Errorf("counted %d budget blocks; a broken store is not a used-up budget", metrics.blocked)
	}
}

// ctxCheckingBudget is the real meter, but it reports whether the context
// Settle got was already canceled.
type ctxCheckingBudget struct {
	Budget
	settleCtxErr chan error
}

func (b ctxCheckingBudget) Settle(ctx context.Context, r *meter.Reservation, actual int64) error {
	b.settleCtxErr <- ctx.Err()
	return b.Budget.Settle(ctx, r, actual)
}

// When the agent hangs up, its request context is canceled. Settle must still
// get a live context, or a store behind the network (Valkey) would refuse the
// call and the reservation would stay held.
func TestSettleSurvivesHangUp(t *testing.T) {
	providerGotIt := make(chan struct{}, 1)
	hangs := func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // so the server notices the hang-up
		providerGotIt <- struct{}{}
		<-r.Context().Done()
	}
	opts, _ := budgetSetup(t)
	budget := ctxCheckingBudget{Budget: opts.Budget, settleCtxErr: make(chan error, 1)}
	opts.Budget = budget
	proxyURL, _ := newTestProxyWithOptions(t, hangs, opts)

	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-providerGotIt; cancel() }() // the agent hangs up mid-call
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxyURL+"/v1/chat/completions",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+keyBot)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}

	select {
	case err := <-budget.settleCtxErr:
		if err != nil {
			t.Errorf("Settle got a context that was already done (%v); the reservation would leak", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Settle was never called")
	}
}
