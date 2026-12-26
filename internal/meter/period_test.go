package meter

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// clock is a time source the test moves by hand; safe for concurrent use.
type clock struct{ ns atomic.Int64 }

func newClock(t time.Time) *clock { c := &clock{}; c.set(t); return c }
func (c *clock) set(t time.Time)  { c.ns.Store(t.UnixNano()) }
func (c *clock) now() time.Time   { return time.Unix(0, c.ns.Load()).UTC() }

// periodMeter: team "pay" (100 tokens, refills every p) with agent "bot"
// (own limit 60), on a clock the test moves.
func periodMeter(t *testing.T, p Period, start time.Time) (*Meter, *clock) {
	t.Helper()
	c := newClock(start)
	m, err := NewWithStore(Config{
		Teams:   map[string]int64{"pay": 100},
		Periods: map[string]Period{"pay": p},
		Agents:  map[string]AgentBudget{"bot": {Team: "pay", Limit: ptr(60)}},
	}, newTestStore(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	m.now = c.now
	return m, c
}

// spend reserves tokens for "bot" and charges all of them.
func spend(t *testing.T, m *Meter, tokens int64) error {
	t.Helper()
	r, err := m.Reserve(t.Context(), "bot", tokens, 0)
	if err != nil {
		return err
	}
	settle(t, m, r, tokens)
	return nil
}

// Tests that use a store start in the future: Valkey deletes a key whose
// expiry is already past. lastHourOf* is 23:00 UTC before the next reset.
func lastHourOfTomorrow() time.Time {
	return time.Now().UTC().Truncate(24 * time.Hour).Add(47 * time.Hour)
}

func lastHourOfNextMonth() time.Time {
	n := time.Now().UTC()
	return time.Date(n.Year(), n.Month()+2, 1, 0, 0, 0, 0, time.UTC).Add(-time.Hour)
}

func TestWindow(t *testing.T) {
	tests := []struct {
		p                    Period
		at, suffix, resetsAt string
	}{
		{PeriodDay, "2026-12-27T00:00:00Z", "@2026-12-27", "2026-12-28T00:00:00Z"},
		{PeriodDay, "2026-12-27T23:59:59.999Z", "@2026-12-27", "2026-12-28T00:00:00Z"},
		{PeriodDay, "2026-12-31T12:00:00Z", "@2026-12-31", "2027-01-01T00:00:00Z"},
		{PeriodDay, "2026-12-27T23:30:00-05:00", "@2026-12-28", "2026-12-29T00:00:00Z"}, // UTC, not local time
		{PeriodMonth, "2026-12-27T10:00:00Z", "@2026-12", "2027-01-01T00:00:00Z"},
		{PeriodMonth, "2028-02-29T23:59:59Z", "@2028-02", "2028-03-01T00:00:00Z"}, // leap year
		{PeriodNone, "2026-12-27T10:00:00Z", "", ""},
	}
	for _, tt := range tests {
		at, err := time.Parse(time.RFC3339Nano, tt.at)
		if err != nil {
			t.Fatal(err)
		}
		suffix, resetsAt := window(tt.p, at)
		got := ""
		if !resetsAt.IsZero() {
			got = resetsAt.Format(time.RFC3339)
		}
		if suffix != tt.suffix || got != tt.resetsAt {
			t.Errorf("window(%q, %s) = %q, %s; want %q, %s", tt.p, tt.at, suffix, got, tt.suffix, tt.resetsAt)
		}
	}
}

func TestBudgetRefillsEveryPeriod(t *testing.T) {
	for _, tt := range []struct {
		p     Period
		start time.Time
	}{{PeriodDay, lastHourOfTomorrow()}, {PeriodMonth, lastHourOfNextMonth()}} {
		t.Run(string(tt.p), func(t *testing.T) {
			m, c := periodMeter(t, tt.p, tt.start)
			if err := spend(t, m, 60); err != nil {
				t.Fatal(err)
			}
			if err := spend(t, m, 1); !errors.Is(err, ErrOverBudget) {
				t.Fatalf("over the limit in the same period: got %v, want ErrOverBudget", err)
			}
			c.set(tt.start.Add(time.Hour)) // the next period has begun
			if err := spend(t, m, 60); err != nil {
				t.Fatalf("new period: %v", err)
			}
			s := snap(t, m)
			if a := find(s.Agents, "bot"); a.Used != 60 || a.ResetsAt == nil || !a.ResetsAt.After(c.now()) {
				t.Errorf("agent in the new period: used %d, resetsAt %v; want 60 and a time ahead", a.Used, a.ResetsAt)
			}
			if tm := find(s.Teams, "pay"); tm.Used != 60 || tm.ResetsAt == nil {
				t.Errorf("team in the new period: used %d, resetsAt %v; want 60 and a time", tm.Used, tm.ResetsAt)
			}
		})
	}
}

func TestBudgetWithoutPeriodNeverRefills(t *testing.T) {
	start := lastHourOfTomorrow()
	m, c := periodMeter(t, PeriodNone, start)
	if err := spend(t, m, 60); err != nil {
		t.Fatal(err)
	}
	c.set(start.Add(40 * 24 * time.Hour))
	if err := spend(t, m, 1); !errors.Is(err, ErrOverBudget) {
		t.Errorf("40 days later: got %v, want ErrOverBudget (no period, no refill)", err)
	}
	if a := find(snap(t, m).Agents, "bot"); a.ResetsAt != nil {
		t.Errorf("resetsAt = %v, want none", a.ResetsAt)
	}
}

// A call that starts before midnight and ends after it is charged to the day
// it was reserved in, never to the new day.
func TestReservationSettlesInItsOwnPeriod(t *testing.T) {
	start := lastHourOfTomorrow().Add(59*time.Minute + 59*time.Second) // 23:59:59
	m, c := periodMeter(t, PeriodDay, start)
	r, err := m.Reserve(t.Context(), "bot", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	c.set(start.Add(2 * time.Second)) // 00:00:01 the next day
	settle(t, m, r, 50)

	if a := find(snap(t, m).Agents, "bot"); a.Used != 0 {
		t.Errorf("new day: used %d, want 0", a.Used)
	}
	old, _ := window(PeriodDay, start)
	got, err := m.store.Counts(t.Context(), []string{"bot" + old}, []string{"pay" + old})
	if err != nil {
		t.Fatal(err)
	}
	if got.Agents["bot"+old].Used != 50 || got.Teams["pay"+old].Used != 50 {
		t.Errorf("old day: %+v, want 50 used on agent and team", got)
	}
}

// Many calls while the day changes: neither day may go over budget, and
// nothing stays reserved. Run with -race.
func TestConcurrentReserveAcrossMidnight(t *testing.T) {
	start := lastHourOfTomorrow().Add(59*time.Minute + 59*time.Second)
	m, c := periodMeter(t, PeriodDay, start)
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for range 20 {
				if r, err := m.Reserve(t.Context(), "bot", 3, 0); err == nil {
					settle(t, m, r, 3)
				}
			}
		})
	}
	wg.Go(func() { c.set(start.Add(2 * time.Second)) }) // midnight, somewhere in the middle
	wg.Wait()

	d1, _ := window(PeriodDay, start)
	d2, _ := window(PeriodDay, start.Add(2*time.Second))
	got, err := m.store.Counts(t.Context(), []string{"bot" + d1, "bot" + d2}, []string{"pay" + d1, "pay" + d2})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{d1, d2} {
		if a := got.Agents["bot"+d]; a.Used > 60 || a.Reserved != 0 {
			t.Errorf("day %s: agent used %d reserved %d; want ≤ 60 and 0", d, a.Used, a.Reserved)
		}
		if tm := got.Teams["pay"+d]; tm.Used > 100 || tm.Reserved != 0 {
			t.Errorf("day %s: team used %d reserved %d; want ≤ 100 and 0", d, tm.Used, tm.Reserved)
		}
	}
}
