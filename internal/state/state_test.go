package state

import (
	"errors"
	"sync"
	"testing"

	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
)

func ptr(n int64) *int64 { return &n }

func file(botLimit int64, withHelper bool) agents.File {
	f := agents.File{
		Teams: []agents.Team{{Name: "pay", Budget: 1 << 40}},
		Agents: []agents.Agent{
			{Name: "bot", Team: "pay", Owner: "o", Budget: ptr(botLimit), KeySHA256: agents.HashKey("key-bot")},
		},
	}
	if withHelper {
		f.Agents = append(f.Agents, agents.Agent{Name: "helper", Team: "pay", Owner: "o", KeySHA256: agents.HashKey("key-helper")})
	}
	return f
}

func TestEmptyStateFailsClosed(t *testing.T) {
	s := New()
	if s.Ready() {
		t.Error("new state should not be ready")
	}
	if _, ok := s.Lookup("key-bot"); ok {
		t.Error("no key may be valid before the first Apply")
	}
	if err := allow(t, s, "bot"); !errors.Is(err, meter.ErrUnknownAgent) {
		t.Errorf("Allow = %v, want ErrUnknownAgent", err)
	}
}

func TestApply(t *testing.T) {
	s := New()
	if err := s.Apply(file(50, false)); err != nil {
		t.Fatal(err)
	}
	if !s.Ready() {
		t.Error("state should be ready after Apply")
	}
	a, ok := s.Lookup("key-bot")
	if !ok || a.Name != "bot" {
		t.Fatalf("Lookup = %+v, %v", a, ok)
	}

	spend(t, s, "bot", 50)
	if err := allow(t, s, "bot"); !errors.Is(err, meter.ErrOverBudget) {
		t.Fatalf("bot at its limit: %v", err)
	}

	// Live change: raise bot's limit and add helper. Usage is kept.
	if err := s.Apply(file(80, true)); err != nil {
		t.Fatal(err)
	}
	if err := allow(t, s, "bot"); err != nil {
		t.Errorf("bot after raising the limit: %v", err)
	}
	if _, ok := s.Lookup("key-helper"); !ok {
		t.Error("helper's key should work after Apply")
	}
	if got := snap(t, s).Agents[0].Used; got != 50 {
		t.Errorf("bot used = %d, want 50 (kept across Apply)", got)
	}

	// Remove helper again.
	if err := s.Apply(file(80, false)); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Lookup("key-helper"); ok {
		t.Error("helper's key must stop working when it is removed")
	}
}

func TestApplyInvalidKeepsOldConfig(t *testing.T) {
	s := New()
	if err := s.Apply(file(50, false)); err != nil {
		t.Fatal(err)
	}
	bad := file(50, false)
	bad.Agents[0].Owner = "" // owner is required
	if err := s.Apply(bad); err == nil {
		t.Fatal("Apply of an invalid config should fail")
	}
	if _, ok := s.Lookup("key-bot"); !ok {
		t.Error("old config must stay active after a failed Apply")
	}
}

// TestConcurrentApply swaps the config while requests are served. Run with -race.
func TestConcurrentApply(t *testing.T) {
	s := New()
	if err := s.Apply(file(1<<40, true)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 500 {
			if err := s.Apply(file(1<<40, i%2 == 0)); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range 8 {
		wg.Go(func() {
			for range 500 {
				if a, ok := s.Lookup("key-bot"); ok {
					if r, err := s.Reserve(t.Context(), a.Name, 0, 1); err == nil {
						settle(t, s, r, 1)
					}
				}
				_ = snap(t, s)
			}
		})
	}
	wg.Wait()
	for _, a := range snap(t, s).Agents {
		if a.Name == "bot" && a.Used != 8*500 {
			t.Errorf("bot used = %d, want %d", a.Used, 8*500)
		}
	}
}

// allow asks "may agent send a request?" with a zero-token reservation.
func allow(t testing.TB, s *State, agent string) error {
	r, err := s.Reserve(t.Context(), agent, 0, 0)
	settle(t, s, r, 0)
	return err
}

// spend charges tokens to agent the way a finished request does.
func spend(t testing.TB, s *State, agent string, tokens int64) {
	r, err := s.Reserve(t.Context(), agent, 0, 0)
	if err != nil {
		t.Errorf("reserve: %v", err)
	}
	settle(t, s, r, tokens)
}

// snap and settle report an error as a test failure: the memory store never
// fails. Safe to use from goroutines.
func snap(t testing.TB, s *State) meter.Snapshot {
	t.Helper()
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Errorf("snapshot: %v", err)
	}
	return snap
}

func settle(t testing.TB, s *State, r *meter.Reservation, actual int64) {
	t.Helper()
	if err := s.Settle(t.Context(), r, actual); err != nil {
		t.Errorf("settle: %v", err)
	}
}
