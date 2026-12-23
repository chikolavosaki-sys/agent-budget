package meter

import (
	"context"
	"fmt"
	"strconv"

	"github.com/valkey-io/valkey-go"
)

// maxExact is the largest whole number a Lua 5.1 number (a double) holds
// exactly. Valkey runs our scripts in Lua 5.1, so bigger values are refused.
const maxExact = 1 << 53

// reserveLua is the budget rule of grant(), run inside Valkey so that check
// and reserve are one atomic step for every proxy replica.
// KEYS: agent hash, team hash. ARGV: agent limit ("" = none), team limit,
// input, max output. Returns {ok, maxOutput, held, left, byAgent}.
const reserveLua = `
local a = redis.call('HMGET', KEYS[1], 'used', 'reserved')
local t = redis.call('HMGET', KEYS[2], 'used', 'reserved')
local teamLimit, input, maxOut = tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4])
local left = teamLimit - (tonumber(t[1]) or 0) - (tonumber(t[2]) or 0)
local byAgent = 0
if ARGV[1] ~= '' then
  local own = tonumber(ARGV[1]) - (tonumber(a[1]) or 0) - (tonumber(a[2]) or 0)
  if own < left then left, byAgent = own, 1 end
end
if left <= 0 or input > left then return {0, 0, 0, left, byAgent} end
local out = math.min(maxOut, left - input)
if maxOut > 0 and out < 1 then return {0, 0, 0, left, byAgent} end
local held = input + out
redis.call('HINCRBY', KEYS[1], 'reserved', held)
redis.call('HINCRBY', KEYS[2], 'reserved', held)
return {1, out, held, left, byAgent}`

// settleLua frees held tokens and charges actual ones, on both hashes at once.
// KEYS: agent hash, team hash. ARGV: held, actual.
const settleLua = `
local held, actual = tonumber(ARGV[1]), tonumber(ARGV[2])
redis.call('HINCRBY', KEYS[1], 'reserved', -held)
redis.call('HINCRBY', KEYS[2], 'reserved', -held)
if actual > 0 then
  redis.call('HINCRBY', KEYS[1], 'used', actual)
  redis.call('HINCRBY', KEYS[2], 'used', actual)
end
return 1`

// ValkeyStore keeps the counters in Valkey, so every proxy replica shares
// them and they survive a proxy restart. Each agent and each team is one
// hash with the fields "used" and "reserved". Safe for concurrent use.
type ValkeyStore struct {
	client  valkey.Client
	prefix  string // keys: prefix+"agent:"+name, prefix+"team:"+name
	reserve *valkey.Lua
	settle  *valkey.Lua
}

// NewValkeyStore returns a store that uses client and puts prefix before
// every key (for example "agentbudget:"). The caller closes client.
func NewValkeyStore(client valkey.Client, prefix string) *ValkeyStore {
	return &ValkeyStore{
		client:  client,
		prefix:  prefix,
		reserve: valkey.NewLuaScript(reserveLua),
		settle:  valkey.NewLuaScript(settleLua),
	}
}

func (s *ValkeyStore) agentKey(name string) string { return s.prefix + "agent:" + name }
func (s *ValkeyStore) teamKey(name string) string  { return s.prefix + "team:" + name }

// Reserve runs reserveLua.
func (s *ValkeyStore) Reserve(ctx context.Context, req Request) (Result, error) {
	if req.TeamLimit > maxExact || (req.AgentLimit != nil && *req.AgentLimit > maxExact) ||
		req.Input > maxExact || req.MaxOutput > maxExact {
		return Result{}, fmt.Errorf("numbers above %d are not supported by the Valkey store", int64(maxExact))
	}
	agentLimit := ""
	if req.AgentLimit != nil {
		agentLimit = itoa(*req.AgentLimit)
	}
	v, err := ints(s.reserve.Exec(ctx, s.client,
		[]string{s.agentKey(req.Agent), s.teamKey(req.Team)},
		[]string{agentLimit, itoa(req.TeamLimit), itoa(req.Input), itoa(req.MaxOutput)}), 5)
	if err != nil {
		return Result{}, fmt.Errorf("valkey reserve: %w", err)
	}
	return Result{OK: v[0] == 1, MaxOutput: v[1], Held: v[2], Left: v[3], ByAgent: v[4] == 1}, nil
}

// Settle runs settleLua.
func (s *ValkeyStore) Settle(ctx context.Context, agent, team string, held, actual int64) error {
	err := s.settle.Exec(ctx, s.client, []string{s.agentKey(agent), s.teamKey(team)},
		[]string{itoa(held), itoa(max(actual, 0))}).Error()
	if err != nil {
		return fmt.Errorf("valkey settle: %w", err)
	}
	return nil
}

// Counts reads all hashes in one round trip (one HMGET per agent and team).
func (s *ValkeyStore) Counts(ctx context.Context, agents, teams []string) (Counts, error) {
	c := Counts{Agents: make(map[string]Count, len(agents)), Teams: make(map[string]Count, len(teams))}
	if len(agents)+len(teams) == 0 {
		return c, nil
	}
	cmds := make(valkey.Commands, 0, len(agents)+len(teams))
	for _, a := range agents {
		cmds = append(cmds, s.client.B().Hmget().Key(s.agentKey(a)).Field("used", "reserved").Build())
	}
	for _, t := range teams {
		cmds = append(cmds, s.client.B().Hmget().Key(s.teamKey(t)).Field("used", "reserved").Build())
	}
	for i, res := range s.client.DoMulti(ctx, cmds...) {
		count, err := hashCount(res)
		if err != nil {
			return Counts{}, fmt.Errorf("valkey counts: %w", err)
		}
		if i < len(agents) {
			c.Agents[agents[i]] = count
		} else {
			c.Teams[teams[i-len(agents)]] = count
		}
	}
	return c, nil
}

// ints reads an array reply of exactly n integers (what our scripts return).
func ints(res valkey.ValkeyResult, n int) ([]int64, error) {
	arr, err := res.ToArray()
	if err != nil {
		return nil, err
	}
	if len(arr) != n {
		return nil, fmt.Errorf("got %d values, want %d", len(arr), n)
	}
	v := make([]int64, n)
	for i := range arr {
		if v[i], err = arr[i].ToInt64(); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// hashCount reads an HMGET used/reserved reply; a missing field counts as 0.
func hashCount(res valkey.ValkeyResult) (Count, error) {
	arr, err := res.ToArray()
	if err != nil {
		return Count{}, err
	}
	if len(arr) != 2 {
		return Count{}, fmt.Errorf("got %d fields, want 2", len(arr))
	}
	var v [2]int64
	for i := range arr {
		if arr[i].IsNil() {
			continue // the agent or team has not spent anything yet
		}
		if v[i], err = arr[i].AsInt64(); err != nil {
			return Count{}, err
		}
	}
	return Count{Used: v[0], Reserved: v[1]}, nil
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
