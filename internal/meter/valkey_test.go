package meter

import (
	"crypto/rand"
	"os"
	"testing"

	"github.com/valkey-io/valkey-go"
)

// newTestStore returns a Valkey store when VALKEY_ADDR is set, else the
// memory store. So `VALKEY_ADDR=127.0.0.1:6379 go test ./internal/meter/`
// (make test-valkey) runs the meter tests against a real Valkey.
//
// Each test gets its own random key prefix, so tests never share counters,
// and nothing is ever deleted: pointing VALKEY_ADDR at a Valkey with real
// data cannot destroy it. Use a throwaway Valkey anyway.
func newTestStore(t testing.TB) Store {
	t.Helper()
	addr := os.Getenv("VALKEY_ADDR")
	if addr == "" {
		return newMemoryStore()
	}
	client, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{addr}, DisableCache: true})
	if err != nil {
		t.Fatalf("connect to Valkey at %s: %v", addr, err)
	}
	t.Cleanup(client.Close)
	return NewValkeyStore(client, "test:"+rand.Text()+":")
}

// TestValkeyStoreIsUsed makes sure make test-valkey really talks to Valkey:
// the counters must be visible as hashes under the store's prefix.
func TestValkeyStoreIsUsed(t *testing.T) {
	store, ok := newTestStore(t).(*ValkeyStore)
	if !ok {
		t.Skip("VALKEY_ADDR is not set: the meter tests ran against the memory store")
	}
	m, err := NewWithStore(Config{Teams: map[string]int64{"pay": 100}, Agents: map[string]AgentBudget{"bot": {Team: "pay"}}}, store, 0)
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.Reserve(t.Context(), "bot", 5, 10)
	if err != nil {
		t.Fatal(err)
	}
	settle(t, m, r, 12)

	got, err := store.client.Do(t.Context(), store.client.B().Hget().Key(store.teamKey("pay")).Field("used").Build()).AsInt64()
	if err != nil || got != 12 {
		t.Errorf("Valkey hash %s used = %d (%v), want 12", store.teamKey("pay"), got, err)
	}
}

// Budgets above 2^53 cannot be counted exactly in Lua: refused, not wrong.
func TestValkeyStoreRefusesHugeNumbers(t *testing.T) {
	store, ok := newTestStore(t).(*ValkeyStore)
	if !ok {
		t.Skip("VALKEY_ADDR is not set")
	}
	if _, err := store.Reserve(t.Context(), Request{Agent: "a", Team: "t", TeamLimit: maxExact + 1}); err == nil {
		t.Error("a team limit above 2^53 was accepted")
	}
}
