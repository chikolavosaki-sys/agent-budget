package meter

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// afterTTL is a moment at which every reservation made now has expired.
func afterTTL() time.Time { return time.Now().Add(DefaultHoldTTL + time.Minute) }

// A reservation that is never settled (its proxy died) is charged in full
// when it expires. A Settle that comes later changes nothing.
func TestSweepChargesExpiredHolds(t *testing.T) {
	m := testMeter(t)
	r, err := m.Reserve(t.Context(), "bot", 5, 10) // holds 15 on bot and team pay
	if err != nil {
		t.Fatal(err)
	}

	n, err := m.Sweep(t.Context(), afterTTL())
	if err != nil || n != 1 {
		t.Fatalf("Sweep = %d, %v; want 1 hold ended", n, err)
	}
	want := []Usage{
		{Name: "pay", Used: 15, Reserved: 0, Limit: ptr(100), Remaining: ptr(85)},
		{Name: "search", Used: 0, Reserved: 0, Limit: ptr(1000), Remaining: ptr(1000)},
	}
	assertUsages(t, "teams after sweep", snap(t, m).Teams, want)
	if bot := find(snap(t, m).Agents, "bot"); bot.Used != 15 || bot.Reserved != 0 {
		t.Errorf("bot after sweep: %s, want used 15, reserved 0", fmtUsage(bot))
	}

	if err := m.Settle(t.Context(), r, 3); !errors.Is(err, ErrReservationExpired) {
		t.Errorf("late Settle = %v, want ErrReservationExpired", err)
	}
	assertUsages(t, "teams after late settle", snap(t, m).Teams, want)
	if n, err := m.Sweep(t.Context(), afterTTL()); err != nil || n != 0 {
		t.Errorf("second Sweep = %d, %v; want 0", n, err)
	}
}

// Sweep only ends expired holds: a running call keeps its reservation, and a
// settled one is not charged again.
func TestSweepLeavesLiveHolds(t *testing.T) {
	m := testMeter(t)
	running, err := m.Reserve(t.Context(), "bot", 5, 10)
	if err != nil {
		t.Fatal(err)
	}
	done, err := m.Reserve(t.Context(), "free", 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	settle(t, m, done, 4)

	if n, err := m.Sweep(t.Context(), time.Now()); err != nil || n != 0 {
		t.Fatalf("Sweep = %d, %v; want 0 (nothing expired yet)", n, err)
	}
	if pay := find(snap(t, m).Teams, "pay"); pay.Used != 4 || pay.Reserved != 15 {
		t.Errorf("pay: %s, want used 4, reserved 15", fmtUsage(pay))
	}
	settle(t, m, running, 7)
	if pay := find(snap(t, m).Teams, "pay"); pay.Used != 11 || pay.Reserved != 0 {
		t.Errorf("pay: %s, want used 11, reserved 0", fmtUsage(pay))
	}
}

// Settle and Sweep race for the same holds: a sweeper keeps expiring
// everything while workers reserve and settle. Each hold must be charged
// exactly once — the real tokens if Settle won, the whole hold if Sweep won —
// and nothing may stay reserved.
func TestSweepRacesSettle(t *testing.T) {
	m := testMeter(t) // agent finder, team search: 1000
	var want atomic.Int64

	stop := make(chan struct{})
	var sweeper sync.WaitGroup
	sweeper.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := m.Sweep(t.Context(), afterTTL()); err != nil {
				t.Errorf("sweep: %v", err)
				return
			}
		}
	})

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for range 4 {
				r, err := m.Reserve(t.Context(), "finder", 1, 1) // holds 2
				if err != nil {
					t.Errorf("reserve: %v", err)
					return
				}
				switch err := m.Settle(t.Context(), r, 1); {
				case err == nil:
					want.Add(1) // Settle won: the real token
				case errors.Is(err, ErrReservationExpired):
					want.Add(r.Tokens()) // Sweep won: the whole hold
				default:
					t.Errorf("settle: %v", err)
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	sweeper.Wait()

	search := find(snap(t, m).Teams, "search")
	t.Logf("charged %d tokens for 200 calls (1 if settled, 2 if swept)", search.Used)
	if search.Used != want.Load() || search.Reserved != 0 {
		t.Errorf("search: %s, want used %d, reserved 0 (a hold was charged twice or lost)", fmtUsage(search), want.Load())
	}
}
