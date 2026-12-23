package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	budgetv1 "github.com/chikolavosaki-sys/agent-budget/api/v1alpha1"
	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
	"github.com/chikolavosaki-sys/agent-budget/internal/state"
)

// A replica that is not the leader must still apply every TokenBudget (it
// enforces them with its own copy of the limits) but must not write status;
// once it becomes the leader, it writes status.
func TestNonLeaderAppliesConfigButLeavesStatus(t *testing.T) {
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
	var leader atomic.Bool // starts as a follower
	live := state.New()
	rec := &TokenBudgetReconciler{
		Client: mgr.GetClient(), Target: live, StatusInterval: 100 * time.Millisecond,
		IsLeader: leader.Load,
	}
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
	t.Cleanup(func() { cancel(); <-stopped })

	k8s, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	tb := &budgetv1.TokenBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ops"},
		Spec: budgetv1.TokenBudgetSpec{
			Limit:  100,
			Agents: []budgetv1.AgentSpec{{Name: "pager-bot", Owner: "ops-lead", KeySHA256: agents.HashKey("key-pager")}},
		},
	}
	if err := k8s.Create(ctx, tb); err != nil {
		t.Fatal(err)
	}
	readyCondition := func() (*metav1.Condition, error) {
		var got budgetv1.TokenBudget
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(tb), &got); err != nil {
			return nil, err
		}
		return meta.FindStatusCondition(got.Status.Conditions, budgetv1.ConditionReady), nil
	}

	// Follower: the key works...
	eventually(t, func() error {
		if _, ok := live.Lookup("key-pager"); !ok {
			return errors.New("the follower has not applied the TokenBudget")
		}
		return nil
	})
	// ...but status stays empty through many status intervals.
	time.Sleep(10 * rec.StatusInterval)
	if c, err := readyCondition(); err != nil || c != nil {
		t.Fatalf("a follower wrote status: Ready = %+v, err %v", c, err)
	}

	// Leader: status gets written.
	leader.Store(true)
	eventually(t, func() error {
		c, err := readyCondition()
		if err != nil {
			return err
		}
		if c == nil || c.Status != metav1.ConditionTrue {
			return fmt.Errorf("Ready = %+v, want True once leader", c)
		}
		return nil
	})
}
