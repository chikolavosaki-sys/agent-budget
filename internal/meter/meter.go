// Package meter holds the per-agent and per-team token limits and decides
// whether an agent may send another request. The counters themselves live in
// a Store (in memory by default).
package meter

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultHoldTTL is how long a reservation is held if it is never settled
// (its proxy died, or the store could not be reached). Then it is charged
// in full. A call that runs longer than this is charged in full too.
const DefaultHoldTTL = 15 * time.Minute

var (
	// ErrUnknownAgent means the meter has never heard of this agent. We fail
	// closed: unknown agent, no access.
	ErrUnknownAgent = errors.New("unknown agent")
	// ErrNoBudget means the agent's team has no budget configured.
	ErrNoBudget = errors.New("team has no budget")
	// ErrOverBudget means the agent or its team has used its whole budget.
	ErrOverBudget = errors.New("over token budget")
	// ErrStoreUnavailable means the counters could not be read or changed.
	// The budget state is unknown, so the request is refused (fail closed).
	ErrStoreUnavailable = errors.New("budget store unavailable")
	// ErrReservationExpired means a call outlived its reservation: the hold
	// expired before Settle, and its whole size was charged then.
	ErrReservationExpired = errors.New("reservation expired before it was settled")
)

// AgentBudget says which team an agent belongs to and, optionally, how many
// tokens the agent itself may use.
type AgentBudget struct {
	Team  string
	Limit *int64 // nil = no budget of its own; only the team budget applies
}

// Config is everything the meter needs to know at start.
type Config struct {
	Teams  map[string]int64       // team name → token limit
	Agents map[string]AgentBudget // agent name → team and optional own limit
}

// Usage is a point-in-time view of one budget holder (a team or an agent).
type Usage struct {
	Name      string `json:"name"`
	Team      string `json:"team,omitempty"` // set for agents
	Used      int64  `json:"used"`
	Reserved  int64  `json:"reserved"`            // held for requests still running
	Limit     *int64 `json:"limit,omitempty"`     // nil for agents without their own budget
	Remaining *int64 `json:"remaining,omitempty"` // limit - used - reserved; nil when Limit is nil
}

// Snapshot is the usage of every team and every agent.
type Snapshot struct {
	Teams  []Usage `json:"teams"`
	Agents []Usage `json:"agents"`
}

// Meter enforces token limits per agent and per team. It is safe for
// concurrent use: mu guards the limits; the counters live in store, which
// guards itself.
type Meter struct {
	mu sync.RWMutex

	// Limits: replaced as a whole by Update, never changed in place, so a
	// reader may keep using the maps it got after unlocking.
	teamLimit  map[string]int64
	agentTeam  map[string]string
	agentLimit map[string]int64 // only agents with their own budget

	// Used and reserved tokens. Update never touches them, so a config change
	// does not forget what was spent or what running requests hold.
	store   Store
	holdTTL time.Duration
}

// Reservation holds tokens for one request until Settle. MaxOutput is how
// many answer tokens the request may use; the proxy puts it in max_tokens.
type Reservation struct {
	MaxOutput int64
	id        string // the store's hold
	agent     string
	team      string // the team at reserve time, so Settle frees the same one
	tokens    int64  // input estimate + MaxOutput
	settled   atomic.Bool
}

// New returns a Meter for cfg. Every agent's team must have a budget.
func New(cfg Config) (*Meter, error) { return NewWithStore(cfg, newMemoryStore(), 0) }

// NewWithStore returns a Meter for cfg that keeps its counters in store
// (for example a ValkeyStore shared by several proxies). Unsettled
// reservations expire after holdTTL (0 = DefaultHoldTTL); see Sweep.
func NewWithStore(cfg Config, store Store, holdTTL time.Duration) (*Meter, error) {
	if holdTTL <= 0 {
		holdTTL = DefaultHoldTTL
	}
	m := &Meter{store: store, holdTTL: holdTTL}
	if err := m.Update(cfg); err != nil {
		return nil, err
	}
	return m, nil
}

// Update replaces all limits with the ones in cfg while the meter is in use.
// Tokens already used are kept: an agent or team that stays in the config
// continues from its current count. If cfg is invalid, nothing changes.
func (m *Meter) Update(cfg Config) error {
	// Build the new maps first, without the lock, so a bad config cannot
	// leave the meter half-updated.
	teamLimit := make(map[string]int64, len(cfg.Teams))
	agentTeam := make(map[string]string, len(cfg.Agents))
	agentLimit := make(map[string]int64)
	for team, limit := range cfg.Teams {
		teamLimit[team] = limit
	}
	for agent, b := range cfg.Agents {
		if _, ok := teamLimit[b.Team]; !ok {
			return fmt.Errorf("agent %q: team %q: %w", agent, b.Team, ErrNoBudget)
		}
		agentTeam[agent] = b.Team
		if b.Limit != nil {
			agentLimit[agent] = *b.Limit
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.teamLimit, m.agentTeam, m.agentLimit = teamLimit, agentTeam, agentLimit
	return nil
}

// Record charges tokens to the agent and its team directly, without a
// reservation (requests use Reserve and Settle). Unknown agents and
// non-positive values are ignored.
func (m *Meter) Record(ctx context.Context, agent string, tokens int64) error {
	m.mu.RLock()
	team, ok := m.agentTeam[agent]
	m.mu.RUnlock()
	if !ok || tokens <= 0 {
		return nil
	}
	if err := m.store.Charge(ctx, agent, team, tokens); err != nil {
		return fmt.Errorf("agent %q: %w: %w", agent, ErrStoreUnavailable, err)
	}
	return nil
}

// Tokens is how many tokens the reservation holds: input estimate + MaxOutput.
func (r *Reservation) Tokens() int64 { return r.tokens }

// Reserve sets tokens aside for one request, for the agent and its team at
// once, so requests running in parallel cannot together overshoot a budget.
// input is the estimated prompt size; maxOutput the longest answer the agent
// asked for (0 = no answer, e.g. embeddings). If less is left, the answer is
// shortened to fit: Reservation.MaxOutput is what it may use. Reserve fails
// only when nothing is left for this request. Every successful Reserve must
// be followed by exactly one Settle. Errors wrap ErrUnknownAgent,
// ErrOverBudget or ErrStoreUnavailable.
func (m *Meter) Reserve(ctx context.Context, agent string, input, maxOutput int64) (*Reservation, error) {
	input, maxOutput = max(input, 0), max(maxOutput, 0) // never trust negative numbers
	m.mu.RLock()
	team, known := m.agentTeam[agent]
	req := Request{
		ID: rand.Text(), Expires: time.Now().Add(m.holdTTL),
		Agent: agent, Team: team, TeamLimit: m.teamLimit[team], Input: input, MaxOutput: maxOutput,
	}
	if limit, ok := m.agentLimit[agent]; ok {
		req.AgentLimit = &limit
	}
	m.mu.RUnlock() // never hold our lock during a store call (it may be a network call)
	if !known {
		return nil, fmt.Errorf("agent %q: %w", agent, ErrUnknownAgent)
	}

	res, err := m.store.Reserve(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent %q: %w: %w", agent, ErrStoreUnavailable, err)
	}
	if !res.OK {
		return nil, refusal(req, res)
	}
	return &Reservation{MaxOutput: res.MaxOutput, id: req.ID, agent: agent, team: team, tokens: res.Held}, nil
}

// refusal builds the error for a refused Reserve. It names the budget that
// ran out, so its owner knows where to look.
func refusal(req Request, res Result) error {
	who := fmt.Sprintf("agent %q: team %q", req.Agent, req.Team)
	if res.ByAgent {
		who = fmt.Sprintf("agent %q", req.Agent)
	}
	switch {
	case res.Left <= 0:
		return fmt.Errorf("%s has no tokens left: %w", who, ErrOverBudget)
	case req.Input > res.Left:
		return fmt.Errorf("%s has only %d tokens left, the prompt needs about %d: %w", who, res.Left, req.Input, ErrOverBudget)
	default:
		return fmt.Errorf("%s has no tokens left for an answer: %w", who, ErrOverBudget)
	}
}

// Settle ends a reservation: it frees the reserved tokens and charges the
// actual ones to the agent and the team it was reserved for. Call it exactly
// once per reservation, on every path (use defer); a second call does nothing.
// A failed Settle is not retried: the store may have applied it already, and
// doing it twice would charge twice; the hold expires instead (see Sweep).
// Errors wrap ErrStoreUnavailable or ErrReservationExpired.
func (m *Meter) Settle(ctx context.Context, r *Reservation, actual int64) error {
	if r == nil || !r.settled.CompareAndSwap(false, true) {
		return nil // nil, or already settled
	}
	released, err := m.store.Settle(ctx, r.id, r.agent, r.team, actual)
	if err != nil {
		return fmt.Errorf("agent %q: settle %d tokens: %w: %w", r.agent, r.tokens, ErrStoreUnavailable, err)
	}
	if !released {
		return fmt.Errorf("agent %q: %d tokens charged: %w", r.agent, r.tokens, ErrReservationExpired)
	}
	return nil
}

// Sweep ends reservations that expired at or before now without being
// settled, charging each in full (fail closed). Call it regularly: from every
// proxy is fine, each hold ends once. It returns how many it ended.
func (m *Meter) Sweep(ctx context.Context, now time.Time) (int, error) {
	n, err := m.store.Sweep(ctx, now)
	if err != nil {
		return n, fmt.Errorf("sweep expired reservations: %w: %w", ErrStoreUnavailable, err)
	}
	return n, nil
}

// Snapshot returns the usage of every team and every agent, sorted by name.
func (m *Meter) Snapshot(ctx context.Context) (Snapshot, error) {
	m.mu.RLock()
	teamLimit, agentTeam, agentLimit := m.teamLimit, m.agentTeam, m.agentLimit
	m.mu.RUnlock()

	counts, err := m.store.Counts(ctx, slices.Collect(maps.Keys(agentTeam)), slices.Collect(maps.Keys(teamLimit)))
	if err != nil {
		return Snapshot{}, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	s := Snapshot{
		Teams:  make([]Usage, 0, len(teamLimit)),
		Agents: make([]Usage, 0, len(agentTeam)),
	}
	for team, limit := range teamLimit {
		c := counts.Teams[team]
		s.Teams = append(s.Teams, usage(team, "", c.Used, c.Reserved, &limit))
	}
	for agent, team := range agentTeam {
		var limit *int64
		if l, ok := agentLimit[agent]; ok {
			limit = &l
		}
		c := counts.Agents[agent]
		s.Agents = append(s.Agents, usage(agent, team, c.Used, c.Reserved, limit))
	}
	byName := func(a, b Usage) int { return cmp.Compare(a.Name, b.Name) }
	slices.SortFunc(s.Teams, byName)
	slices.SortFunc(s.Agents, byName)
	return s, nil
}

func usage(name, team string, used, reserved int64, limit *int64) Usage {
	u := Usage{Name: name, Team: team, Used: used, Reserved: reserved, Limit: limit}
	if limit != nil {
		remaining := max(0, *limit-used-reserved)
		u.Remaining = &remaining
	}
	return u
}
