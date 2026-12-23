package meter

import (
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"
)

// forwarder sits between a client and Valkey and can cut the line, which
// looks to the client exactly like Valkey going down: open connections
// break and new ones are refused. The real Valkey is never touched.
type forwarder struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func newForwarder(t *testing.T, target string) *forwarder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &forwarder{ln: ln}
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return // cut
			}
			out, err := net.Dial("tcp", target) //nolint:gosec // G704: target is the tester's own VALKEY_ADDR
			if err != nil {
				_ = in.Close()
				continue
			}
			f.mu.Lock()
			f.conns = append(f.conns, in, out)
			f.mu.Unlock()
			go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
			go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
		}
	}()
	t.Cleanup(f.cut)
	return f
}

func (f *forwarder) addr() string { return f.ln.Addr().String() }

// cut stops accepting and closes every connection.
func (f *forwarder) cut() {
	_ = f.ln.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		_ = c.Close()
	}
	f.conns = nil
}

// When Valkey goes down, every store call must fail within its deadline —
// reads included, which valkey-go would otherwise retry forever.
func TestValkeyStoreFailsFastWhenDown(t *testing.T) {
	addr := os.Getenv("VALKEY_ADDR")
	if addr == "" {
		t.Skip("VALKEY_ADDR is not set")
	}
	fwd := newForwarder(t, addr)
	client, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{fwd.addr()}, DisableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	m, err := NewWithStore(Config{
		Teams:  map[string]int64{"pay": 100},
		Agents: map[string]AgentBudget{"bot": {Team: "pay"}},
	}, NewValkeyStore(client, "test:"+rand.Text()+":"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(t.Context()); err != nil {
		t.Fatalf("Snapshot while Valkey is up: %v", err)
	}

	fwd.cut()

	calls := map[string]func() error{
		"Snapshot": func() error { _, err := m.Snapshot(t.Context()); return err },
		"Reserve":  func() error { _, err := m.Reserve(t.Context(), "bot", 1, 1); return err },
		"Sweep":    func() error { _, err := m.Sweep(t.Context(), time.Now()); return err },
	}
	var wg sync.WaitGroup
	for name, call := range calls {
		wg.Go(func() {
			done := make(chan error, 1)
			start := time.Now()
			go func() { done <- call() }()
			select {
			case err := <-done:
				if !errors.Is(err, ErrStoreUnavailable) {
					t.Errorf("%s = %v, want ErrStoreUnavailable", name, err)
				}
				t.Logf("%s failed after %v: %v", name, time.Since(start).Round(time.Millisecond), err)
			case <-time.After(valkeyTimeout + time.Second):
				t.Errorf("%s still waiting %v after Valkey went down: it must fail within %v",
					name, valkeyTimeout+time.Second, valkeyTimeout)
			}
		})
	}
	wg.Wait()
}
