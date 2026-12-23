package meter

import (
	"errors"
	"fmt"
	"sync"
	"testing"
)

func ptr(n int64) *int64 { return &n }

// allow asks "may agent send a request?" the way the proxy does, with a
// reservation of zero tokens that is settled at once.
func allow(t testing.TB, m *Meter, agent string) error {
	r, err := m.Reserve(t.Context(), agent, 0, 0)
	settle(t, m, r, 0)
	return err
}

// snap, settle and record call the meter and report an error as a test
// failure: a working store never fails. Safe to use from goroutines.
func snap(t testing.TB, m *Meter) Snapshot {
	t.Helper()
	s, err := m.Snapshot(t.Context())
	if err != nil {
		t.Errorf("snapshot: %v", err)
	}
	return s
}

func settle(t testing.TB, m *Meter, r *Reservation, actual int64) {
	t.Helper()
	if err := m.Settle(t.Context(), r, actual); err != nil {
		t.Errorf("settle: %v", err)
	}
}

func record(t testing.TB, m *Meter, agent string, tokens int64) {
	t.Helper()
	if err := m.Record(t.Context(), agent, tokens); err != nil {
		t.Errorf("record: %v", err)
	}
}

// testMeter: team "pay" (100 tokens) with agents "bot" (own limit 30) and
// "free" (no own limit); team "search" (1000) with agent "finder".
// With VALKEY_ADDR set, it counts in Valkey (see newTestStore).
func testMeter(t *testing.T) *Meter {
	t.Helper()
	m, err := NewWithStore(Config{
		Teams: map[string]int64{"pay": 100, "search": 1000},
		Agents: map[string]AgentBudget{
			"bot":    {Team: "pay", Limit: ptr(30)},
			"free":   {Team: "pay"},
			"finder": {Team: "search"},
		},
	}, newTestStore(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestNewRejectsAgentWithoutTeamBudget(t *testing.T) {
	_, err := New(Config{
		Teams:  map[string]int64{"pay": 100},
		Agents: map[string]AgentBudget{"lost": {Team: "nowhere"}},
	})
	if !errors.Is(err, ErrNoBudget) {
		t.Fatalf("err = %v, want ErrNoBudget", err)
	}
}

func TestAllow(t *testing.T) {
	tests := []struct {
		name    string
		spend   map[string]int64 // agent → tokens recorded before the check
		agent   string
		wantErr error // nil = allowed
	}{
		{name: "fresh agent", agent: "bot"},
		{name: "agent just under own limit", spend: map[string]int64{"bot": 29}, agent: "bot"},
		{name: "agent at own limit", spend: map[string]int64{"bot": 30}, agent: "bot", wantErr: ErrOverBudget},
		{name: "agent without own limit uses team budget", spend: map[string]int64{"free": 99}, agent: "free"},
		{name: "team limit reached by teammates", spend: map[string]int64{"bot": 20, "free": 80}, agent: "free", wantErr: ErrOverBudget},
		{name: "team limit blocks agent under own limit", spend: map[string]int64{"free": 100}, agent: "bot", wantErr: ErrOverBudget},
		{name: "other team is not affected", spend: map[string]int64{"free": 500}, agent: "finder"},
		{name: "unknown agent fails closed", agent: "ghost", wantErr: ErrUnknownAgent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := testMeter(t)
			for agent, tokens := range tt.spend {
				record(t, m, agent, tokens)
			}
			err := allow(t, m, tt.agent)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("Allow() = %v, want allowed", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("Allow() = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestRecordIgnoresBadInput(t *testing.T) {
	m := testMeter(t)
	record(t, m, "bot", 5)
	record(t, m, "bot", -100)
	record(t, m, "bot", 0)
	record(t, m, "ghost", 50) // unknown agent: ignored, not charged to anyone

	s := snap(t, m)
	if got := find(s.Agents, "bot").Used; got != 5 {
		t.Errorf("bot used = %d, want 5", got)
	}
	if got := find(s.Teams, "pay").Used; got != 5 {
		t.Errorf("pay used = %d, want 5", got)
	}
}

func TestSnapshot(t *testing.T) {
	m := testMeter(t)
	record(t, m, "bot", 40) // over its own limit of 30
	record(t, m, "free", 10)

	s := snap(t, m)
	wantTeams := []Usage{
		{Name: "pay", Used: 50, Limit: ptr(100), Remaining: ptr(50)},
		{Name: "search", Used: 0, Limit: ptr(1000), Remaining: ptr(1000)},
	}
	wantAgents := []Usage{
		{Name: "bot", Team: "pay", Used: 40, Limit: ptr(30), Remaining: ptr(0)},
		{Name: "finder", Team: "search"},
		{Name: "free", Team: "pay", Used: 10},
	}
	assertUsages(t, "teams", s.Teams, wantTeams)
	assertUsages(t, "agents", s.Agents, wantAgents)
}

func TestNewCopiesConfig(t *testing.T) {
	cfg := Config{
		Teams:  map[string]int64{"pay": 10},
		Agents: map[string]AgentBudget{"bot": {Team: "pay"}},
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Teams["pay"] = 999 // changing the caller's maps must not change the meter
	delete(cfg.Agents, "bot")
	if got := *find(snap(t, m).Teams, "pay").Limit; got != 10 {
		t.Errorf("limit = %d, want 10", got)
	}
	if err := allow(t, m, "bot"); err != nil {
		t.Errorf("bot should still be known: %v", err)
	}
}

// TestConcurrentRecord runs many goroutines at once. Without the mutex,
// `go test -race` reports a data race and the totals come out wrong.
func TestConcurrentRecord(t *testing.T) {
	const (
		workers   = 100
		perWorker = 1000
	)
	m, err := New(Config{
		Teams: map[string]int64{"pay": 1 << 40},
		Agents: map[string]AgentBudget{
			"a": {Team: "pay", Limit: ptr(1 << 40)},
			"b": {Team: "pay"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := range workers {
		agent := "a"
		if i%2 == 1 {
			agent = "b"
		}
		wg.Go(func() {
			for range perWorker {
				_ = allow(t, m, agent)
				record(t, m, agent, 1)
				_ = snap(t, m)
			}
		})
	}
	wg.Wait()

	s := snap(t, m)
	for _, agent := range []string{"a", "b"} {
		if got, want := find(s.Agents, agent).Used, int64(workers/2*perWorker); got != want {
			t.Errorf("agent %s used = %d, want %d (lost updates!)", agent, got, want)
		}
	}
	if got, want := find(s.Teams, "pay").Used, int64(workers*perWorker); got != want {
		t.Errorf("team used = %d, want %d (lost updates!)", got, want)
	}
}

func find(us []Usage, name string) Usage {
	for _, u := range us {
		if u.Name == name {
			return u
		}
	}
	return Usage{}
}

func assertUsages(t *testing.T, what string, got, want []Usage) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d entries, want %d", what, len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Name != w.Name || g.Team != w.Team || g.Used != w.Used || g.Reserved != w.Reserved ||
			!eqPtr(g.Limit, w.Limit) || !eqPtr(g.Remaining, w.Remaining) {
			t.Errorf("%s[%d] = %s, want %s", what, i, fmtUsage(g), fmtUsage(w))
		}
	}
}

func eqPtr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func fmtUsage(u Usage) string {
	s := func(p *int64) any {
		if p == nil {
			return "nil"
		}
		return *p
	}
	return fmt.Sprint(u.Name, " team=", u.Team, " used=", u.Used, " reserved=", u.Reserved,
		" limit=", s(u.Limit), " remaining=", s(u.Remaining))
}

func TestUpdateKeepsUsage(t *testing.T) {
	m := testMeter(t)
	record(t, m, "bot", 30) // bot is at its own limit of 30
	if err := allow(t, m, "bot"); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("before update: %v, want ErrOverBudget", err)
	}

	// Raise bot's limit, drop "free", add "newbie".
	err := m.Update(Config{
		Teams: map[string]int64{"pay": 100, "search": 1000},
		Agents: map[string]AgentBudget{
			"bot":    {Team: "pay", Limit: ptr(60)},
			"finder": {Team: "search"},
			"newbie": {Team: "pay"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := allow(t, m, "bot"); err != nil {
		t.Errorf("bot after raising its limit: %v", err)
	}
	if got := find(snap(t, m).Agents, "bot").Used; got != 30 {
		t.Errorf("bot used = %d after update, want 30 (usage must be kept)", got)
	}
	if got := find(snap(t, m).Teams, "pay").Used; got != 30 {
		t.Errorf("team used = %d after update, want 30", got)
	}
	if err := allow(t, m, "free"); !errors.Is(err, ErrUnknownAgent) {
		t.Errorf("removed agent: %v, want ErrUnknownAgent", err)
	}
	if err := allow(t, m, "newbie"); err != nil {
		t.Errorf("new agent: %v", err)
	}
}

func TestUpdateWithBadConfigChangesNothing(t *testing.T) {
	m := testMeter(t)
	err := m.Update(Config{
		Teams:  map[string]int64{"pay": 1},
		Agents: map[string]AgentBudget{"bot": {Team: "nowhere"}},
	})
	if !errors.Is(err, ErrNoBudget) {
		t.Fatalf("err = %v, want ErrNoBudget", err)
	}
	if err := allow(t, m, "finder"); err != nil {
		t.Errorf("old config must still be active: %v", err)
	}
}

// TestConcurrentUpdate changes the limits while requests are being counted.
// Run with -race.
func TestConcurrentUpdate(t *testing.T) {
	m := testMeter(t)
	cfgs := []Config{
		{Teams: map[string]int64{"pay": 1 << 40}, Agents: map[string]AgentBudget{"bot": {Team: "pay"}}},
		{Teams: map[string]int64{"pay": 1 << 40}, Agents: map[string]AgentBudget{"bot": {Team: "pay", Limit: ptr(1 << 40)}}},
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 1000 {
			if err := m.Update(cfgs[i%2]); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range 10 {
		wg.Go(func() {
			for range 1000 {
				_ = allow(t, m, "bot")
				record(t, m, "bot", 1)
				_ = snap(t, m)
			}
		})
	}
	wg.Wait()
	if got := find(snap(t, m).Agents, "bot").Used; got != 10*1000 {
		t.Errorf("bot used = %d, want %d (no update may lose tokens)", got, 10*1000)
	}
}
