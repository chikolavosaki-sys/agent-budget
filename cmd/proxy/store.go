package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/valkey-io/valkey-go"

	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
)

// storeConfig is how the proxy keeps its counters.
type storeConfig struct {
	kind     string        // "memory" or "valkey"
	addr     string        // Valkey host:port
	password string        // never logged
	holdTTL  time.Duration // RESERVATION_TTL
}

// sweepEvery is how often expired reservations are charged and removed.
const sweepEvery = 30 * time.Second

// valkeyPrefix comes before every key this proxy writes to Valkey.
const valkeyPrefix = "agentbudget:"

// parseStoreConfig reads BUDGET_STORE, VALKEY_ADDR, VALKEY_PASSWORD and
// RESERVATION_TTL. getenv is os.Getenv (a parameter, so tests need no env).
func parseStoreConfig(getenv func(string) string, md mode) (storeConfig, error) {
	c := storeConfig{
		kind: getenv("BUDGET_STORE"), addr: getenv("VALKEY_ADDR"),
		password: getenv("VALKEY_PASSWORD"), holdTTL: meter.DefaultHoldTTL,
	}
	if raw := getenv("RESERVATION_TTL"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return c, fmt.Errorf("RESERVATION_TTL must be a positive duration like 15m, got %q", raw)
		}
		c.holdTTL = d
	}
	switch c.kind {
	case "", "memory":
		c.kind = "memory"
	case "valkey":
		if c.addr == "" {
			return c, errors.New("BUDGET_STORE=valkey needs VALKEY_ADDR (host:port)")
		}
		if md == modeWatchOnly {
			return c, errors.New("BUDGET_STORE=valkey needs budgets: set AGENTS_FILE or BUDGET_SOURCE")
		}
	default:
		return c, fmt.Errorf(`BUDGET_STORE must be "memory" or "valkey", got %q`, c.kind)
	}
	return c, nil
}

// newMeter builds the meter for c. closeStore releases its connection (a
// no-op for memory); call it after the last request has settled.
func newMeter(c storeConfig) (m *meter.Meter, closeStore func(), err error) {
	if c.kind == "memory" {
		m, err = meter.NewWithStore(meter.Config{}, meter.NewMemoryStore(), c.holdTTL)
		return m, func() {}, err
	}
	client, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:       []string{c.addr},
		Password:          c.password,
		ForceSingleClient: true, // our sweep script needs one Valkey server, not a cluster
		DisableCache:      true, // every read must see the latest counters
	})
	if err != nil {
		return nil, nil, fmt.Errorf("connect to Valkey at %s: %w", c.addr, err)
	}
	m, err = meter.NewWithStore(meter.Config{}, meter.NewValkeyStore(client, valkeyPrefix), c.holdTTL)
	if err != nil {
		client.Close()
		return nil, nil, err
	}
	return m, client.Close, nil
}

// runSweeper charges and removes expired reservations every interval until
// ctx ends. Every replica runs one; each hold is still charged only once.
func runSweeper(ctx context.Context, m *meter.Meter, every time.Duration, logger *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			n, err := m.Sweep(ctx, now)
			if err != nil {
				logger.Warn("could not sweep expired reservations", slog.String("error", err.Error()))
			} else if n > 0 {
				logger.Warn("expired reservations charged in full", slog.Int("count", n))
			}
		}
	}
}
