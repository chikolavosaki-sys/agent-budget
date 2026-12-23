package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	budgetv1 "github.com/chikolavosaki-sys/agent-budget/api/v1alpha1"
	"github.com/chikolavosaki-sys/agent-budget/internal/controller"
	"github.com/chikolavosaki-sys/agent-budget/internal/state"
)

// leaderElectionID names the Lease that proxy replicas compete for: its
// holder writes TokenBudget status.
const leaderElectionID = "agent-budget-proxy"

// newKubernetesManager builds a controller-runtime manager that watches
// TokenBudgets and applies them to live. It does not start it.
//
// Every replica applies the TokenBudgets; only the one holding the Lease
// (leader election) writes their status. The Lease lives in POD_NAMESPACE,
// or, if that is empty, in the pod's own namespace (outside a cluster,
// POD_NAMESPACE must be set).
//
// The cluster is found the usual way: the KUBECONFIG env var, the pod's
// service account when running in a cluster, then ~/.kube/config. (The
// --kubeconfig flag does not apply: this command parses no flags.)
func newKubernetesManager(logger *slog.Logger, live *state.State) (manager.Manager, error) {
	// controller-runtime logs through logr; send it to our slog logger.
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("find Kubernetes cluster: %w", err)
	}

	// The scheme tells the client which Go type belongs to which Kubernetes
	// kind. We only read and write TokenBudgets.
	scheme := runtime.NewScheme()
	if err := budgetv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register TokenBudget types: %w", err)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"}, // off for now; metrics come in M4
		HealthProbeBindAddress: "0",                                     // the proxy serves /healthz and /readyz itself

		LeaderElection:          true,
		LeaderElectionID:        leaderElectionID,
		LeaderElectionNamespace: os.Getenv("POD_NAMESPACE"),
		// A leader that stops (rolling update) gives up the Lease at once,
		// instead of making the next one wait for it to expire.
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return nil, fmt.Errorf("create controller manager: %w", err)
	}

	rec := &controller.TokenBudgetReconciler{Client: mgr.GetClient(), Target: live, IsLeader: closed(mgr.Elected())}
	if err := rec.SetupWithManager(mgr); err != nil {
		return nil, err
	}
	return mgr, nil
}

// closed returns a function that reports, without blocking, whether ch is
// closed. The manager closes Elected() once this replica becomes the leader.
func closed(ch <-chan struct{}) func() bool {
	return func() bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
}
