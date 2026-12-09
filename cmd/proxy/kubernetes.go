package main

import (
	"fmt"
	"log/slog"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	budgetv1 "github.com/chikolavosaki-sys/agent-budget/api/v1alpha1"
	"github.com/chikolavosaki-sys/agent-budget/internal/controller"
	"github.com/chikolavosaki-sys/agent-budget/internal/state"
)

// newKubernetesManager builds a controller-runtime manager that watches
// TokenBudgets and applies them to live. It does not start it.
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
	})
	if err != nil {
		return nil, fmt.Errorf("create controller manager: %w", err)
	}

	rec := &controller.TokenBudgetReconciler{Client: mgr.GetClient(), Target: live}
	if err := rec.SetupWithManager(mgr); err != nil {
		return nil, err
	}
	return mgr, nil
}
