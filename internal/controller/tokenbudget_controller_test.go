package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	budgetv1 "github.com/chikolavosaki-sys/agent-budget/api/v1alpha1"
	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
	"github.com/chikolavosaki-sys/agent-budget/internal/state"
)

// TestControllerWithEnvtest runs the controller against a real kube-apiserver
// and etcd (envtest). The steps share one cluster and run in order.
//
// Run it with `make test`, which downloads the binaries and sets
// KUBEBUILDER_ASSETS. Plain `go test` skips it.
func TestControllerWithEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run `make test` to include envtest")
	}
	logf.SetLogger(logr.Discard())

	cfg := startEnvtest(t)

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := budgetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		// Each test builds its own manager with a "tokenbudget" controller;
		// controller-runtime allows a name once per process unless told not to check.
		Controller: ctrlconfig.Controller{SkipNameValidation: new(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	live := state.New()
	rec := &TokenBudgetReconciler{Client: mgr.GetClient(), Target: live, StatusInterval: 200 * time.Millisecond}
	if err := rec.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := mgr.Start(ctx); err != nil {
			t.Errorf("manager: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-stopped }) // runs before env.Stop (cleanups are LIFO)

	// A direct client (no cache) for the test's own reads and writes.
	k8s, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	get := func(name string) *budgetv1.TokenBudget {
		var tb budgetv1.TokenBudget
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, &tb); err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		return &tb
	}
	ready := func(tb *budgetv1.TokenBudget) *metav1.Condition {
		return meta.FindStatusCondition(tb.Status.Conditions, budgetv1.ConditionReady)
	}

	t.Run("empty cluster: proxy gets an empty config and refuses every key", func(t *testing.T) {
		eventually(t, func() error {
			if !live.Ready() {
				return errors.New("no config applied yet")
			}
			return nil
		})
		if _, ok := live.Lookup("key-invoice"); ok {
			t.Error("no key may work in an empty cluster")
		}
	})

	t.Run("creating a TokenBudget makes its keys work", func(t *testing.T) {
		tb := &budgetv1.TokenBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "payments"},
			Spec: budgetv1.TokenBudgetSpec{
				Limit: 100,
				Agents: []budgetv1.AgentSpec{
					{Name: "invoice-bot", Owner: "payments-lead", Limit: ptr(50), KeySHA256: agents.HashKey("key-invoice")},
					{Name: "refund-bot", Owner: "payments-lead", KeySHA256: agents.HashKey("key-refund")},
				},
			},
		}
		if err := k8s.Create(ctx, tb); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() error {
			a, ok := live.Lookup("key-invoice")
			if !ok || a.Name != "default/invoice-bot" || a.Team != "default/payments" {
				return fmt.Errorf("Lookup = %+v, %v", a, ok)
			}
			return nil
		})
		eventually(t, func() error {
			tb := get("payments")
			c := ready(tb)
			if c == nil || c.Status != metav1.ConditionTrue || c.Reason != budgetv1.ReasonApplied {
				return fmt.Errorf("Ready condition = %+v", c)
			}
			if tb.Status.ObservedGeneration != tb.Generation {
				return fmt.Errorf("observedGeneration %d, generation %d", tb.Status.ObservedGeneration, tb.Generation)
			}
			return nil
		})
	})

	t.Run("usage in the proxy shows up in the status", func(t *testing.T) {
		r, err := live.Reserve(t.Context(), "default/invoice-bot", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := live.Settle(t.Context(), r, 30); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() error {
			st := get("payments").Status
			if st.Used != 30 || st.Remaining != 70 {
				return fmt.Errorf("used %d remaining %d, want 30 and 70", st.Used, st.Remaining)
			}
			if len(st.Agents) != 2 || st.Agents[0].Name != "invoice-bot" || st.Agents[0].Used != 30 {
				return fmt.Errorf("agents = %+v", st.Agents)
			}
			return nil
		})
	})

	t.Run("lowering the limit in YAML blocks the agent live", func(t *testing.T) {
		if err := allow(t, live, "default/invoice-bot"); err != nil {
			t.Fatalf("before the change: %v", err)
		}
		tb := get("payments")
		tb.Spec.Limit = 20 // team has used 30
		if err := k8s.Update(ctx, tb); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() error {
			if err := allow(t, live, "default/invoice-bot"); !errors.Is(err, meter.ErrOverBudget) {
				return fmt.Errorf("Allow = %w, want ErrOverBudget", err)
			}
			return nil
		})
		if got := snapshotUsed(t, live, "default/invoice-bot"); got != 30 {
			t.Errorf("used = %d after the change, want 30 (usage is kept)", got)
		}
	})

	t.Run("a TokenBudget that reuses a key gets a Conflict", func(t *testing.T) {
		copycat := &budgetv1.TokenBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "copycat"},
			Spec: budgetv1.TokenBudgetSpec{
				Limit:  1000,
				Agents: []budgetv1.AgentSpec{{Name: "thief", Owner: "someone", KeySHA256: agents.HashKey("key-invoice")}},
			},
		}
		if err := k8s.Create(ctx, copycat); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() error {
			c := ready(get("copycat"))
			if c == nil || c.Status != metav1.ConditionFalse || c.Reason != budgetv1.ReasonConflict {
				return fmt.Errorf("Ready condition = %+v", c)
			}
			return nil
		})
		if a, _ := live.Lookup("key-invoice"); a.Name != "default/invoice-bot" {
			t.Errorf("the older budget must keep its key, got %q", a.Name)
		}
	})

	t.Run("Kubernetes rejects an invalid TokenBudget", func(t *testing.T) {
		bad := &budgetv1.TokenBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "bad"},
			Spec: budgetv1.TokenBudgetSpec{
				Limit:  -1,
				Agents: []budgetv1.AgentSpec{{Name: "Bad Name", Owner: "", KeySHA256: "not-a-hash"}},
			},
		}
		err := k8s.Create(ctx, bad)
		if !apierrors.IsInvalid(err) {
			t.Fatalf("Create = %v, want an Invalid error", err)
		}
	})

	t.Run("a daily budget shows when it refills", func(t *testing.T) {
		daily := &budgetv1.TokenBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "daily"},
			Spec: budgetv1.TokenBudgetSpec{
				Limit:  500,
				Period: budgetv1.PeriodDay,
				Agents: []budgetv1.AgentSpec{{Name: "demo-bot", Owner: "demo", KeySHA256: agents.HashKey("key-daily")}},
			},
		}
		if err := k8s.Create(ctx, daily); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() error {
			st := get("daily").Status
			if st.ResetsAt == nil {
				return errors.New("status.resetsAt is not set")
			}
			now := time.Now().UTC()
			if wait := st.ResetsAt.Sub(now); wait <= 0 || wait > 24*time.Hour {
				return fmt.Errorf("resetsAt %s is not within the next 24 h of %s", st.ResetsAt.UTC(), now)
			}
			return nil
		})
		if c := ready(get("payments")); c == nil {
			t.Fatal("payments lost its Ready condition")
		}
		if st := get("payments").Status; st.ResetsAt != nil {
			t.Errorf("payments has no period but resetsAt = %s", st.ResetsAt)
		}
	})

	t.Run("Kubernetes rejects an unknown period", func(t *testing.T) {
		bad := &budgetv1.TokenBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "weekly"},
			Spec:       budgetv1.TokenBudgetSpec{Limit: 1, Period: "Weekly"},
		}
		if err := k8s.Create(ctx, bad); !apierrors.IsInvalid(err) {
			t.Fatalf("Create = %v, want an Invalid error", err)
		}
	})

	t.Run("deleting a TokenBudget removes its keys and frees them", func(t *testing.T) {
		if err := k8s.Delete(ctx, get("payments")); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() error {
			if _, ok := live.Lookup("key-refund"); ok {
				return errors.New("refund-bot's key still works")
			}
			if a, ok := live.Lookup("key-invoice"); !ok || a.Name != "default/thief" {
				return fmt.Errorf("key-invoice should now belong to copycat's agent, got %+v %v", a, ok)
			}
			return nil
		})
		eventually(t, func() error {
			if c := ready(get("copycat")); c == nil || c.Status != metav1.ConditionTrue {
				return fmt.Errorf("copycat Ready = %+v, want True once the conflict is gone", c)
			}
			return nil
		})
	})
}

// startEnvtest starts a local kube-apiserver and etcd and installs our CRD.
//
// Under heavy CPU load (for example `go test ./...` running every package at
// once) the apiserver can pass its /healthz check — which anonymous users may
// call — before it accepts our client certificate. envtest's first real
// request, installing the CRD, then fails with 401 "the server has asked for
// the client to provide credentials". A fresh start fixes it, so we try up to
// three times. A real, repeatable problem (for example a broken CRD file)
// still fails all three attempts and fails the test.
func startEnvtest(t *testing.T) *rest.Config {
	t.Helper()
	const attempts = 3
	var errs []error
	for i := 1; i <= attempts; i++ {
		env := &envtest.Environment{
			CRDDirectoryPaths:     []string{"../../config/crd"},
			ErrorIfCRDPathMissing: true,
		}
		cfg, err := env.Start()
		if err == nil {
			t.Cleanup(func() { _ = env.Stop() })
			return cfg
		}
		t.Logf("start envtest, attempt %d of %d: %v", i, attempts, err)
		errs = append(errs, err)
		_ = env.Stop() // stop whatever did start (etcd, apiserver) before retrying
	}
	t.Fatalf("start envtest: %v", errors.Join(errs...))
	return nil
}

func ptr(n int64) *int64 { return &n }

func snapshotUsed(t testing.TB, s *state.State, agent string) int64 {
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Errorf("snapshot: %v", err)
	}
	for _, u := range snap.Agents {
		if u.Name == agent {
			return u.Used
		}
	}
	return -1
}

// eventually retries check until it returns nil or 10 seconds pass. The
// controller works asynchronously, so tests must wait for it.
func eventually(t *testing.T, check func() error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within 10s: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// allow asks "may agent send a request?" with a zero-token reservation.
func allow(t testing.TB, s *state.State, agent string) error {
	r, err := s.Reserve(t.Context(), agent, 0, 0)
	if err := s.Settle(t.Context(), r, 0); err != nil {
		t.Errorf("settle: %v", err)
	}
	return err
}
