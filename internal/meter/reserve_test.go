package meter

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// The team "pay" has 100 tokens; its agent "bot" has 30 of its own and
// "free" has none (see testMeter).
func TestReserve(t *testing.T) {
	tests := []struct {
		name      string
		spend     map[string]int64 // agent → tokens already used
		held      map[string]int64 // agent → tokens held by other running requests
		agent     string
		input     int64
		maxOutput int64
		wantOut   int64 // the answer tokens granted
		wantErr   error // nil = allowed
	}{
		{name: "fits", agent: "bot", input: 5, maxOutput: 10, wantOut: 10},
		{name: "answer shortened to the agent's budget", agent: "bot", input: 5, maxOutput: 100, wantOut: 25},
		{name: "answer shortened to the team's budget", spend: map[string]int64{"free": 90}, agent: "free", input: 2, maxOutput: 50, wantOut: 8},
		{name: "team tighter than agent", spend: map[string]int64{"free": 80}, agent: "bot", input: 5, maxOutput: 100, wantOut: 15},
		{name: "other running requests count", held: map[string]int64{"bot": 20}, agent: "bot", input: 0, maxOutput: 100, wantOut: 10},
		{name: "teammates' running requests count", held: map[string]int64{"free": 95}, agent: "bot", input: 1, maxOutput: 100, wantOut: 4},
		{name: "embeddings need no answer", agent: "bot", input: 30, maxOutput: 0, wantOut: 0},
		{name: "negative numbers count as zero", agent: "bot", input: -100, maxOutput: -5, wantOut: 0},
		{name: "other team is not affected", spend: map[string]int64{"free": 100}, agent: "finder", input: 5, maxOutput: 10, wantOut: 10},
		{name: "budget used up", spend: map[string]int64{"bot": 30}, agent: "bot", input: 0, maxOutput: 10, wantErr: ErrOverBudget},
		{name: "prompt alone too big", agent: "bot", input: 31, maxOutput: 10, wantErr: ErrOverBudget},
		{name: "no room left for an answer", agent: "bot", input: 30, maxOutput: 10, wantErr: ErrOverBudget},
		{name: "held tokens are not free", held: map[string]int64{"free": 100}, agent: "bot", input: 0, maxOutput: 1, wantErr: ErrOverBudget},
		{name: "unknown agent fails closed", agent: "ghost", input: 1, maxOutput: 1, wantErr: ErrUnknownAgent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := testMeter(t)
			for agent, tokens := range tt.spend {
				m.Record(agent, tokens)
			}
			var heldTotal int64
			for agent, tokens := range tt.held {
				if _, err := m.Reserve(agent, tokens, 0); err != nil {
					t.Fatalf("setup: reserve %d for %s: %v", tokens, agent, err)
				}
				if agent == tt.agent {
					heldTotal += tokens
				}
			}

			r, err := m.Reserve(tt.agent, tt.input, tt.maxOutput)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err != nil {
				if got := find(m.Snapshot().Agents, tt.agent).Reserved; got != heldTotal {
					t.Errorf("a refused request must hold nothing: reserved = %d, want %d", got, heldTotal)
				}
				return
			}
			if r.MaxOutput != tt.wantOut {
				t.Errorf("MaxOutput = %d, want %d", r.MaxOutput, tt.wantOut)
			}
			want := heldTotal + max(tt.input, 0) + tt.wantOut
			if got := find(m.Snapshot().Agents, tt.agent).Reserved; got != want {
				t.Errorf("reserved = %d, want %d", got, want)
			}
		})
	}
}

func TestSettle(t *testing.T) {
	tests := []struct {
		name     string
		input    int64
		output   int64
		actual   int64
		wantUsed int64
	}{
		{name: "charges the real tokens", input: 5, output: 10, actual: 12, wantUsed: 12},
		{name: "failed call costs nothing", input: 5, output: 10, actual: 0, wantUsed: 0},
		{name: "prompt bigger than estimated is still charged", input: 2, output: 3, actual: 20, wantUsed: 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := testMeter(t)
			r, err := m.Reserve("bot", tt.input, tt.output)
			if err != nil {
				t.Fatal(err)
			}
			m.Settle(r, tt.actual)
			m.Settle(r, tt.actual) // a second call must change nothing

			s := m.Snapshot()
			bot, pay := find(s.Agents, "bot"), find(s.Teams, "pay")
			if bot.Used != tt.wantUsed || pay.Used != tt.wantUsed {
				t.Errorf("used: bot %d, team %d, want %d", bot.Used, pay.Used, tt.wantUsed)
			}
			if bot.Reserved != 0 || pay.Reserved != 0 {
				t.Errorf("reserved after settle: bot %d, team %d, want 0", bot.Reserved, pay.Reserved)
			}
		})
	}
	m := testMeter(t)
	m.Settle(nil, 5) // must not panic
}

// A request that started before a config change is settled against the team
// it reserved from, and an agent removed meanwhile does not break anything.
func TestSettleAfterConfigChange(t *testing.T) {
	m := testMeter(t)
	moved, err := m.Reserve("free", 5, 5)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := m.Reserve("bot", 5, 5)
	if err != nil {
		t.Fatal(err)
	}
	err = m.Update(Config{
		Teams:  map[string]int64{"pay": 100, "search": 1000},
		Agents: map[string]AgentBudget{"free": {Team: "search"}, "finder": {Team: "search"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	m.Settle(moved, 10)
	m.Settle(removed, 7)

	s := m.Snapshot()
	if pay := find(s.Teams, "pay"); pay.Used != 17 || pay.Reserved != 0 {
		t.Errorf("team pay: used %d reserved %d, want 17 and 0", pay.Used, pay.Reserved)
	}
	if search := find(s.Teams, "search"); search.Used != 0 || search.Reserved != 0 {
		t.Errorf("team search: used %d reserved %d, want 0 and 0", search.Used, search.Reserved)
	}
}

// TestReservationsNeverOvershoot is the reason reservations exist: many
// requests at once, each using every token it was granted, and still no
// budget goes over its limit — not at the end, and not at any moment in
// between. Run with -race.
func TestReservationsNeverOvershoot(t *testing.T) {
	m := testMeter(t) // team pay: 100; bot: 30 of its own
	var allowed, blocked atomic.Int64

	// Watch the invariant while the workers run.
	stop := make(chan struct{})
	watcher := make(chan string, 1)
	go func() {
		defer close(watcher)
		for {
			select {
			case <-stop:
				return
			default:
			}
			s := m.Snapshot()
			if pay := find(s.Teams, "pay"); pay.Used+pay.Reserved > 100 {
				watcher <- fmtUsage(pay)
				return
			}
			if bot := find(s.Agents, "bot"); bot.Used+bot.Reserved > 30 {
				watcher <- fmtUsage(bot)
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for i := range 100 {
		agent := "free"
		if i%2 == 0 {
			agent = "bot"
		}
		wg.Go(func() {
			for range 5 {
				r, err := m.Reserve(agent, 3, 20)
				if err != nil {
					blocked.Add(1)
					continue
				}
				allowed.Add(1)
				m.Settle(r, 3+r.MaxOutput) // worst case: the whole grant is used
			}
		})
	}
	wg.Wait()
	close(stop)
	if over, ok := <-watcher; ok {
		t.Fatalf("budget overshot while requests were running: %s", over)
	}

	s := m.Snapshot()
	pay, bot := find(s.Teams, "pay"), find(s.Agents, "bot")
	t.Logf("allowed %d, blocked %d; team used %d, bot used %d", allowed.Load(), blocked.Load(), pay.Used, bot.Used)
	if pay.Used > 100 || bot.Used > 30 {
		t.Errorf("overshoot: team used %d of 100, bot used %d of 30", pay.Used, bot.Used)
	}
	// A request needs at least 3 + 1 tokens, so at most 3 can be left unused.
	if pay.Used < 97 {
		t.Errorf("team used %d of 100: budget was refused while tokens were left", pay.Used)
	}
	if pay.Reserved != 0 || bot.Reserved != 0 || find(s.Agents, "free").Reserved != 0 {
		t.Errorf("reservations leaked: team %d, bot %d", pay.Reserved, bot.Reserved)
	}
}

// The error names the budget that ran out, so its owner knows where to look.
func TestReserveErrorNamesTheBudget(t *testing.T) {
	m := testMeter(t)
	m.Record("free", 90) // team pay: 10 left; bot's own budget: 30 left
	_, err := m.Reserve("bot", 20, 0)
	if want := `agent "bot": team "pay" has only 10 tokens left, the prompt needs about 20`; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want it to contain %q", err, want)
	}
	m = testMeter(t)
	m.Record("bot", 25) // bot: 5 left; team: 75 left
	_, err = m.Reserve("bot", 20, 0)
	if want := `agent "bot" has only 5 tokens left, the prompt needs about 20`; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want it to contain %q", err, want)
	}
}

// TestReserveIsOneStep: all workers start at the same moment and keep their
// reservations until everyone is done, so they all fight for the same
// tokens. A Store that checks and reserves in two separate steps lets two
// requests both see "enough left", and more is granted than the budget has.
// (TestReservationsNeverOvershoot misses that bug: it does not race hard
// enough, and it trusts the store's own counters, which the bug also breaks.)
func TestReserveIsOneStep(t *testing.T) {
	for range 20 {
		m := testMeter(t) // team pay: 100; agent free has no own budget
		start := make(chan struct{})
		var granted atomic.Int64
		var wg sync.WaitGroup
		for range 200 {
			wg.Go(func() {
				<-start // everyone waits at the same starting line
				if r, err := m.Reserve("free", 1, 1); err == nil {
					granted.Add(r.Tokens()) // held, never settled during the race
				}
			})
		}
		close(start) // go!
		wg.Wait()
		if got := granted.Load(); got != 100 {
			t.Fatalf("granted %d tokens of a 100-token budget, want exactly 100", got)
		}
	}
}
