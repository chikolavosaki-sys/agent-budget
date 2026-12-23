package meter

import (
	"context"
	"sync"
)

// memoryStore keeps the counters in this process's memory: fast, but lost
// on restart and not shared between proxies. Safe for concurrent use.
type memoryStore struct {
	mu     sync.Mutex
	agents map[string]Count
	teams  map[string]Count
}

func newMemoryStore() *memoryStore {
	return &memoryStore{agents: map[string]Count{}, teams: map[string]Count{}}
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
	return Result{OK: true, MaxOutput: out, Held: held, Left: left, ByAgent: byAgent}, nil
}

func (s *memoryStore) Settle(_ context.Context, agentName, teamName string, held, actual int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	agent, team := s.agents[agentName], s.teams[teamName]
	agent.Reserved -= held
	team.Reserved -= held
	if actual > 0 {
		agent.Used += actual
		team.Used += actual
	}
	s.agents[agentName], s.teams[teamName] = agent, team
	return nil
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
