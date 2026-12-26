// Package state holds the live agents and budgets the proxy enforces, and lets
// a config source (the agents file, or the Kubernetes controller) replace them
// while the proxy is running.
package state

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
)

// State implements proxy.Identifier and proxy.Budget. It is safe for
// concurrent use.
//
// Until the first successful Apply, every key is unknown, so every request is
// refused (fail closed).
type State struct {
	registry atomic.Pointer[agents.Registry] // swapped as a whole by Apply
	meter    *meter.Meter

	applyMu sync.Mutex // one Apply at a time
}

// NewWithMeter returns an empty State that counts with m (for example a
// meter backed by Valkey). Until the first Apply every key is unknown.
func NewWithMeter(m *meter.Meter) *State { return &State{meter: m} }

// New returns an empty State that counts in memory.
func New() *State {
	// An empty config has no agents whose team could be missing, so it can
	// never be rejected.
	m, _ := meter.New(meter.Config{})
	return &State{meter: m}
}

// Apply checks f and, if it is valid, makes it the live config. Tokens already
// used are kept. If f is invalid, the old config stays and an error is returned.
func (s *State) Apply(f agents.File) error {
	reg, err := agents.FromFile(f)
	if err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	// Meter first, registry second: a key only becomes valid once the meter
	// already knows its agent, so a new agent is never refused by mistake. A
	// removed agent may be refused a moment before its key disappears — that
	// is the safe direction (fail closed).
	if err := s.meter.Update(MeterConfig(reg)); err != nil {
		return fmt.Errorf("update limits: %w", err)
	}
	s.registry.Store(reg)
	return nil
}

// Ready reports whether a config has been applied at least once.
func (s *State) Ready() bool { return s.registry.Load() != nil }

// Lookup finds the agent that owns a virtual key.
func (s *State) Lookup(key string) (agents.Agent, bool) {
	reg := s.registry.Load()
	if reg == nil {
		return agents.Agent{}, false
	}
	return reg.Lookup(key)
}

// Reserve holds tokens for one request of agent (see meter.Meter.Reserve).
func (s *State) Reserve(ctx context.Context, agent string, input, maxOutput int64) (*meter.Reservation, error) {
	return s.meter.Reserve(ctx, agent, input, maxOutput)
}

// Settle ends a reservation and charges the real tokens.
func (s *State) Settle(ctx context.Context, r *meter.Reservation, actual int64) error {
	return s.meter.Settle(ctx, r, actual)
}

// Snapshot returns the current usage of every team and agent.
func (s *State) Snapshot(ctx context.Context) (meter.Snapshot, error) { return s.meter.Snapshot(ctx) }

// MeterConfig turns a Registry into the limits the meter needs.
func MeterConfig(r *agents.Registry) meter.Config {
	cfg := meter.Config{
		Teams:   make(map[string]int64),
		Periods: make(map[string]meter.Period),
		Agents:  make(map[string]meter.AgentBudget),
	}
	for _, t := range r.Teams() {
		cfg.Teams[t.Name] = t.Budget
		if t.Period != "" {
			cfg.Periods[t.Name] = meter.Period(t.Period)
		}
	}
	for _, a := range r.Agents() {
		cfg.Agents[a.Name] = meter.AgentBudget{Team: a.Team, Limit: a.Budget}
	}
	return cfg
}
