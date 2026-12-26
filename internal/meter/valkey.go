package meter

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/valkey-io/valkey-go"
)

// maxExact is the largest whole number a Lua 5.1 number (a double) holds
// exactly. Valkey runs our scripts in Lua 5.1, so bigger values are refused.
const maxExact = 1 << 53

// reserveLua is the budget rule of grant(), run inside Valkey so that check
// and reserve are one atomic step for every proxy replica.
// On success it also records the hold: a hash {agent, team, held} and its
// expiry in the holds sorted set, and, for a budget with a period, sets when
// the agent and team hashes may be deleted.
// KEYS: agent hash, team hash, holds sorted set, hold hash. ARGV: agent limit
// ("" = none), team limit, input, max output, hold id, expiry (unix ms),
// keep-until (unix ms, "" = forever).
// Returns {ok, maxOutput, held, left, byAgent}.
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
redis.call('HSET', KEYS[4], 'agent', KEYS[1], 'team', KEYS[2], 'held', held)
redis.call('ZADD', KEYS[3], ARGV[6], ARGV[5])
if ARGV[7] ~= '' then
  redis.call('PEXPIREAT', KEYS[1], ARGV[7])
  redis.call('PEXPIREAT', KEYS[2], ARGV[7])
end
return {1, out, held, left, byAgent}`

// settleLua releases a hold: it frees its tokens and charges actual ones, on
// both hashes at once. Whoever removes the hold from the sorted set first —
// settle or sweep — charges it; the other changes nothing. Returns 1 if the
// hold was released, 0 if it had already expired.
// KEYS: agent hash, team hash, holds sorted set, hold hash. ARGV: id, actual.
const settleLua = `
if redis.call('ZREM', KEYS[3], ARGV[1]) == 0 then return 0 end
local held = tonumber(redis.call('HGET', KEYS[4], 'held')) or 0
local actual = tonumber(ARGV[2])
redis.call('DEL', KEYS[4])
redis.call('HINCRBY', KEYS[1], 'reserved', -held)
redis.call('HINCRBY', KEYS[2], 'reserved', -held)
if actual > 0 then
  redis.call('HINCRBY', KEYS[1], 'used', actual)
  redis.call('HINCRBY', KEYS[2], 'used', actual)
end
return 1`

// chargeLua adds tokens to used on both hashes. KEYS: agent, team. ARGV: tokens.
const chargeLua = `
redis.call('HINCRBY', KEYS[1], 'used', ARGV[1])
redis.call('HINCRBY', KEYS[2], 'used', ARGV[1])
return 1`

// sweepLua ends up to ARGV[2] holds that expired at or before ARGV[1]
// (unix ms) and moves each whole hold from reserved to used. It reads the
// agent and team keys from the hold, so it cannot name them in KEYS: fine on
// one Valkey server, not on a Valkey cluster.
// KEYS: holds sorted set. ARGV: now, max holds, hold key prefix.
const sweepLua = `
local ids = redis.call('ZRANGE', KEYS[1], '-inf', ARGV[1], 'BYSCORE', 'LIMIT', 0, tonumber(ARGV[2]))
for _, id in ipairs(ids) do
  local key = ARGV[3] .. id
  local h = redis.call('HMGET', key, 'agent', 'team', 'held')
  local held = tonumber(h[3]) or 0
  if h[1] and h[2] then
    redis.call('HINCRBY', h[1], 'reserved', -held)
    redis.call('HINCRBY', h[1], 'used', held)
    redis.call('HINCRBY', h[2], 'reserved', -held)
    redis.call('HINCRBY', h[2], 'used', held)
  end
  redis.call('ZREM', KEYS[1], id)
  redis.call('DEL', key)
end
return #ids`

// valkeyTimeout bounds every call to Valkey. valkey-go retries read-only
// commands until the context ends, so without it a read could wait forever
// while Valkey is down; a budget check must fail fast instead (503).
const valkeyTimeout = 2 * time.Second

// sweepBatch is how many holds one sweep script ends at most, so one call
// never blocks Valkey for long (a script runs without interruption).
const sweepBatch = 100

// ValkeyStore keeps the counters in Valkey, so every proxy replica shares
// them and they survive a proxy restart. Each agent and each team is one
// hash with the fields "used" and "reserved"; every unsettled reservation
// is a hold (a hash, plus its expiry in one sorted set). Needs one Valkey
// server, not a cluster. Safe for concurrent use.
type ValkeyStore struct {
	client  valkey.Client
	timeout time.Duration // for each call; see valkeyTimeout
	prefix  string        // keys: prefix+"agent:"+name, prefix+"team:"+name, prefix+"holds", prefix+"hold:"+id
	reserve *valkey.Lua
	settle  *valkey.Lua
	charge  *valkey.Lua
	sweep   *valkey.Lua
}

// NewValkeyStore returns a store that uses client and puts prefix before
// every key (for example "agentbudget:"). The caller closes client.
func NewValkeyStore(client valkey.Client, prefix string) *ValkeyStore {
	return &ValkeyStore{
		client:  client,
		timeout: valkeyTimeout,
		prefix:  prefix,
		reserve: valkey.NewLuaScript(reserveLua),
		settle:  valkey.NewLuaScript(settleLua),
		charge:  valkey.NewLuaScript(chargeLua),
		sweep:   valkey.NewLuaScript(sweepLua),
	}
}

func (s *ValkeyStore) agentKey(name string) string { return s.prefix + "agent:" + name }
func (s *ValkeyStore) teamKey(name string) string  { return s.prefix + "team:" + name }
func (s *ValkeyStore) holdsKey() string            { return s.prefix + "holds" }
func (s *ValkeyStore) holdKey(id string) string    { return s.prefix + "hold:" + id }

// bounded gives one call to Valkey its deadline.
func (s *ValkeyStore) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.timeout)
}

// Reserve runs reserveLua.
func (s *ValkeyStore) Reserve(ctx context.Context, req Request) (Result, error) {
	if req.TeamLimit > maxExact || (req.AgentLimit != nil && *req.AgentLimit > maxExact) ||
		req.Input > maxExact || req.MaxOutput > maxExact {
		return Result{}, fmt.Errorf("numbers above %d are not supported by the Valkey store", int64(maxExact))
	}
	ctx, cancel := s.bounded(ctx)
	defer cancel()
	agentLimit, keepUntil := "", ""
	if req.AgentLimit != nil {
		agentLimit = itoa(*req.AgentLimit)
	}
	if !req.KeepUntil.IsZero() {
		keepUntil = itoa(req.KeepUntil.UnixMilli())
	}
	v, err := ints(s.reserve.Exec(ctx, s.client,
		[]string{s.agentKey(req.Agent), s.teamKey(req.Team), s.holdsKey(), s.holdKey(req.ID)},
		[]string{agentLimit, itoa(req.TeamLimit), itoa(req.Input), itoa(req.MaxOutput),
			req.ID, itoa(req.Expires.UnixMilli()), keepUntil}), 5)
	if err != nil {
		return Result{}, fmt.Errorf("valkey reserve: %w", err)
	}
	return Result{OK: v[0] == 1, MaxOutput: v[1], Held: v[2], Left: v[3], ByAgent: v[4] == 1}, nil
}

// Settle runs settleLua.
func (s *ValkeyStore) Settle(ctx context.Context, id, agent, team string, actual int64) (bool, error) {
	ctx, cancel := s.bounded(ctx)
	defer cancel()
	released, err := s.settle.Exec(ctx, s.client,
		[]string{s.agentKey(agent), s.teamKey(team), s.holdsKey(), s.holdKey(id)},
		[]string{id, itoa(max(actual, 0))}).ToInt64()
	if err != nil {
		return false, fmt.Errorf("valkey settle: %w", err)
	}
	return released == 1, nil
}

// Charge runs chargeLua.
func (s *ValkeyStore) Charge(ctx context.Context, agent, team string, tokens int64) error {
	if tokens <= 0 {
		return nil
	}
	ctx, cancel := s.bounded(ctx)
	defer cancel()
	err := s.charge.Exec(ctx, s.client, []string{s.agentKey(agent), s.teamKey(team)}, []string{itoa(tokens)}).Error()
	if err != nil {
		return fmt.Errorf("valkey charge: %w", err)
	}
	return nil
}

// Sweep runs sweepLua until no expired hold is left (each run ends at most
// sweepBatch holds, and has its own deadline).
func (s *ValkeyStore) Sweep(ctx context.Context, now time.Time) (int, error) {
	total := 0
	for {
		batchCtx, cancel := s.bounded(ctx)
		n, err := s.sweep.Exec(batchCtx, s.client, []string{s.holdsKey()},
			[]string{itoa(now.UnixMilli()), strconv.Itoa(sweepBatch), s.holdKey("")}).ToInt64()
		cancel()
		if err != nil {
			return total, fmt.Errorf("valkey sweep: %w", err)
		}
		total += int(n)
		if n < sweepBatch {
			return total, nil
		}
	}
}

// Counts reads all hashes in one round trip (one HMGET per agent and team).
func (s *ValkeyStore) Counts(ctx context.Context, agents, teams []string) (Counts, error) {
	c := Counts{Agents: make(map[string]Count, len(agents)), Teams: make(map[string]Count, len(teams))}
	if len(agents)+len(teams) == 0 {
		return c, nil
	}
	ctx, cancel := s.bounded(ctx)
	defer cancel()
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
