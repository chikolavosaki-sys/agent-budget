package meter

import (
	"context"
	"sync"
	"time"
)

// memoryStore keeps the counters in this process's memory: fast, but lost
// on restart and not shared between proxies. Safe for concurrent use.
type memoryStore struct {
	mu     sync.Mutex
	agents map[string]Count
	teams  map[string]Count
	holds  map[string]hold
}

// hold is one reservation that has not been settled yet.
type hold struct {
	agent, team string
	tokens      int64
	expires     time.Time
}

// NewMemoryStore returns a Store that keeps the counters in this process's
// memory: lost on restart, not shared between proxies.
func NewMemoryStore() Store { return newMemoryStore() }

func newMemoryStore() *memoryStore {
	return &memoryStore{agents: map[string]Count{}, teams: map[string]Count{}, holds: map[string]hold{}}
}

func (s *memoryStore) Reserve(_ context.Context, req Request) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	agent, team := s.agents[req.Agent], s.teams[req.Team]

	left, byAgent := req.TeamLimit-team.Used-team.Reserved, false
	if req.AgentLimit != nil {
		if own := *req.AgentLimit - agent.Used - agent.Reserved; own < left {
			left, byAgent = own, true
		}
	}
	out, ok := grant(left, req.Input, req.MaxOutput)
	if !ok {
		return Result{Left: left, ByAgent: byAgent}, nil
	}
	held := req.Input + out
	agent.Reserved += held
	team.Reserved += held
	s.agents[req.Agent], s.teams[req.Team] = agent, team
	s.holds[req.ID] = hold{agent: req.Agent, team: req.Team, tokens: held, expires: req.Expires}
	return Result{OK: true, MaxOutput: out, Held: held, Left: left, ByAgent: byAgent}, nil
}

func (s *memoryStore) Settle(_ context.Context, id, _, _ string, actual int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.holds[id]
	if !ok {
		return false, nil // expired and swept: already charged in full
	}
	delete(s.holds, id)
	s.add(h.agent, h.team, -h.tokens, max(actual, 0))
	return true, nil
}

func (s *memoryStore) Charge(_ context.Context, agent, team string, tokens int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add(agent, team, 0, max(tokens, 0))
	return nil
}

func (s *memoryStore) Sweep(_ context.Context, now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, h := range s.holds {
		if !h.expires.After(now) { // expired at or before now
			delete(s.holds, id)
			s.add(h.agent, h.team, -h.tokens, h.tokens) // the whole hold becomes used
			n++
		}
	}
	return n, nil
}

// add changes reserved and used of an agent and its team. Callers hold mu.
func (s *memoryStore) add(agentName, teamName string, reserved, used int64) {
	agent, team := s.agents[agentName], s.teams[teamName]
	agent.Reserved += reserved
	team.Reserved += reserved
	agent.Used += used
	team.Used += used
	s.agents[agentName], s.teams[teamName] = agent, team
}

func (s *memoryStore) Counts(_ context.Context, agents, teams []string) (Counts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := Counts{Agents: make(map[string]Count, len(agents)), Teams: make(map[string]Count, len(teams))}
	for _, a := range agents {
		c.Agents[a] = s.agents[a]
	}
	for _, t := range teams {
		c.Teams[t] = s.teams[t]
	}
	return c, nil
}
