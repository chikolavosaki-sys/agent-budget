// Package meter keeps per-agent and per-team token counters in memory and
// decides whether an agent may send another request.
package meter

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sync"
)

var (
	// ErrUnknownAgent means the meter has never heard of this agent. We fail
	// closed: unknown agent, no access.
	ErrUnknownAgent = errors.New("unknown agent")
	// ErrNoBudget means the agent's team has no budget configured.
	ErrNoBudget = errors.New("team has no budget")
	// ErrOverBudget means the agent or its team has used its whole budget.
	ErrOverBudget = errors.New("over token budget")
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

// Meter counts tokens per agent and per team. It is safe for concurrent use:
// every read and write of the maps happens while holding mu.
type Meter struct {
	mu sync.Mutex

	// Limits: replaced as a whole by Update.
	teamLimit  map[string]int64
	agentTeam  map[string]string
	agentLimit map[string]int64 // only agents with their own budget

	// Usage and reservations: never reset by Update, so a config change does
	// not forget what was spent or what running requests hold.
	teamUsed      map[string]int64
	agentUsed     map[string]int64
	teamReserved  map[string]int64
	agentReserved map[string]int64
}

// Reservation holds tokens for one request until Settle. MaxOutput is how
// many answer tokens the request may use; the proxy puts it in max_tokens.
type Reservation struct {
	MaxOutput int64
	agent     string
	team      string // the team at reserve time, so Settle frees the same one
	tokens    int64  // input estimate + MaxOutput
	settled   bool
}

// New returns a Meter for cfg. Every agent's team must have a budget.
func New(cfg Config) (*Meter, error) {
	m := &Meter{
		teamUsed:      make(map[string]int64, len(cfg.Teams)),
		agentUsed:     make(map[string]int64, len(cfg.Agents)),
		teamReserved:  make(map[string]int64, len(cfg.Teams)),
		agentReserved: make(map[string]int64, len(cfg.Agents)),
	}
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
func (m *Meter) Record(agent string, tokens int64) {
	if tokens <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	team, ok := m.agentTeam[agent]
	if !ok {
		return
	}
	m.agentUsed[agent] += tokens
	m.teamUsed[team] += tokens
}

// Tokens is how many tokens the reservation holds: input estimate + MaxOutput.
func (r *Reservation) Tokens() int64 { return r.tokens }

// Reserve sets tokens aside for one request, for the agent and its team at
// once, so requests running in parallel cannot together overshoot a budget.
// input is the estimated prompt size; maxOutput the longest answer the agent
// asked for (0 = no answer, e.g. embeddings). If less is left, the answer is
// shortened to fit: Reservation.MaxOutput is what it may use. Reserve fails
// only when nothing is left for this request. Every successful Reserve must
// be followed by exactly one Settle.
func (m *Meter) Reserve(agent string, input, maxOutput int64) (*Reservation, error) {
	input, maxOutput = max(input, 0), max(maxOutput, 0) // never trust negative numbers
	m.mu.Lock()
	defer m.mu.Unlock()

	team, ok := m.agentTeam[agent]
	if !ok {
		return nil, fmt.Errorf("agent %q: %w", agent, ErrUnknownAgent)
	}
	// left = neither used nor reserved, in the tighter of the two budgets;
	// who names that budget in errors, so its owner knows where to look.
	left := m.teamLimit[team] - m.teamUsed[team] - m.teamReserved[team]
	who := fmt.Sprintf("agent %q: team %q", agent, team)
	if limit, ok := m.agentLimit[agent]; ok {
		if own := limit - m.agentUsed[agent] - m.agentReserved[agent]; own < left {
			left, who = own, fmt.Sprintf("agent %q", agent)
		}
	}
	switch {
	case left <= 0:
		return nil, fmt.Errorf("%s has no tokens left: %w", who, ErrOverBudget)
	case input > left:
		return nil, fmt.Errorf("%s has only %d tokens left, the prompt needs about %d: %w", who, left, input, ErrOverBudget)
	}
	out := min(maxOutput, left-input) // shorten the answer to what is left
	if maxOutput > 0 && out < 1 {
		return nil, fmt.Errorf("%s has no tokens left for an answer: %w", who, ErrOverBudget)
	}

	r := &Reservation{MaxOutput: out, agent: agent, team: team, tokens: input + out}
	m.agentReserved[agent] += r.tokens
	m.teamReserved[team] += r.tokens
	return r, nil
}

// Settle ends a reservation: it frees the reserved tokens and charges the
// actual ones to the agent and the team it was reserved for. Call it exactly
// once per reservation, on every path (use defer); a second call does nothing.
func (m *Meter) Settle(r *Reservation, actual int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r == nil || r.settled {
		return
	}
	r.settled = true
	m.agentReserved[r.agent] -= r.tokens
	m.teamReserved[r.team] -= r.tokens
	if actual > 0 {
		m.agentUsed[r.agent] += actual
		m.teamUsed[r.team] += actual
	}
}

// Snapshot returns the usage of every team and every agent, sorted by name.
func (m *Meter) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	s := Snapshot{
		Teams:  make([]Usage, 0, len(m.teamLimit)),
		Agents: make([]Usage, 0, len(m.agentTeam)),
	}
	for team, limit := range m.teamLimit {
		s.Teams = append(s.Teams, usage(team, "", m.teamUsed[team], m.teamReserved[team], &limit))
	}
	for agent, team := range m.agentTeam {
		var limit *int64
		if l, ok := m.agentLimit[agent]; ok {
			limit = &l
		}
		s.Agents = append(s.Agents, usage(agent, team, m.agentUsed[agent], m.agentReserved[agent], limit))
	}
	byName := func(a, b Usage) int { return cmp.Compare(a.Name, b.Name) }
	slices.SortFunc(s.Teams, byName)
	slices.SortFunc(s.Agents, byName)
	return s
}

func usage(name, team string, used, reserved int64, limit *int64) Usage {
	u := Usage{Name: name, Team: team, Used: used, Reserved: reserved, Limit: limit}
	if limit != nil {
		remaining := max(0, *limit-used-reserved)
		u.Remaining = &remaining
	}
	return u
}
