package meter

import "context"

// Store keeps the token counters (used and reserved) per agent and per team.
// The limits are not stored: the Meter passes them in with every call, so a
// Store shared by several proxies always checks the newest config.
type Store interface {
	// Reserve checks the agent's and the team's budget and, if this request
	// fits, holds its tokens on both, in one atomic step. A refusal is a
	// Result with OK false, not an error; err is only for a broken store.
	Reserve(ctx context.Context, req Request) (Result, error)
	// Settle frees held tokens and charges actual ones (≤ 0: nothing).
	Settle(ctx context.Context, agent, team string, held, actual int64) error
	// Counts returns the counters of the named agents and teams.
	Counts(ctx context.Context, agents, teams []string) (Counts, error)
}

// Request is one reservation and the limits that apply to it.
type Request struct {
	Agent, Team string
	AgentLimit  *int64 // nil: the agent has no budget of its own
	TeamLimit   int64
	Input       int64 // estimated prompt tokens, never negative
	MaxOutput   int64 // longest answer asked for, never negative
}

// Result says what Reserve decided.
type Result struct {
	OK        bool
	MaxOutput int64 // answer tokens granted (when OK)
	Held      int64 // tokens held: Input + MaxOutput (when OK)
	Left      int64 // tokens that were left in the tighter budget
	ByAgent   bool  // the agent's own budget was the tighter one
}

// Count is one agent's or team's counters.
type Count struct{ Used, Reserved int64 }

// Counts holds counters by agent and by team name.
type Counts struct{ Agents, Teams map[string]Count }

// grant is the budget rule every Store must follow: given what is left,
// how many answer tokens may this request use? ok is false when the prompt
// does not fit, or there is no room for even one answer token.
func grant(left, input, maxOutput int64) (out int64, ok bool) {
	if left <= 0 || input > left {
		return 0, false
	}
	out = min(maxOutput, left-input) // shorten the answer to what is left
	if maxOutput > 0 && out < 1 {
		return 0, false
	}
	return out, true
}
