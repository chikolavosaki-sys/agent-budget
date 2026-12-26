package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	budgetv1 "github.com/chikolavosaki-sys/agent-budget/api/v1alpha1"
	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
	"github.com/chikolavosaki-sys/agent-budget/internal/meter"
)

// Target is what the controller configures. *state.State implements it.
type Target interface {
	Apply(agents.File) error
	Snapshot(ctx context.Context) (meter.Snapshot, error)
}

// DefaultStatusInterval is how often the usage in TokenBudget status is refreshed.
const DefaultStatusInterval = 15 * time.Second

// allBudgets is the single work item. Every TokenBudget event maps to it, so
// many changes at once collapse into one reconcile of the whole set.
var allBudgets = reconcile.Request{NamespacedName: types.NamespacedName{Name: "all-token-budgets"}}

// TokenBudgetReconciler keeps the proxy's config equal to the TokenBudgets in
// the cluster, and writes usage back into their status.
type TokenBudgetReconciler struct {
	client.Client
	Target         Target
	StatusInterval time.Duration // 0 = DefaultStatusInterval

	// IsLeader says whether this replica writes status. Every replica
	// applies the config (each keeps its own copy of the limits), but only
	// one writes usage into status, so replicas never fight over the same
	// object. nil = always (one replica, tests).
	IsLeader func() bool

	// Only touched inside Reconcile, which controller-runtime never runs
	// concurrently for one controller (MaxConcurrentReconciles defaults to 1).
	applied     bool
	lastApplied agents.File
}

// +kubebuilder:rbac:groups=budget.agentbudget.dev,resources=tokenbudgets,verbs=get;list;watch
// +kubebuilder:rbac:groups=budget.agentbudget.dev,resources=tokenbudgets/status,verbs=get;update;patch
// Leader election (only the leader writes status), only in the proxy's own namespace:
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;create;update,namespace=agent-budget
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch,namespace=agent-budget

// Reconcile reads every TokenBudget, applies the resulting config to the
// proxy, and updates each TokenBudget's status. It is idempotent: running it
// twice in a row changes nothing the second time.
func (r *TokenBudgetReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	log := logf.FromContext(ctx)

	var list budgetv1.TokenBudgetList
	if err := r.List(ctx, &list); err != nil {
		return reconcile.Result{}, fmt.Errorf("list TokenBudgets: %w", err)
	}

	// 1. Desired state → actual state (the proxy).
	plan := BuildPlan(list.Items)
	if !r.applied || !reflect.DeepEqual(plan.File, r.lastApplied) {
		if err := r.Target.Apply(plan.File); err != nil {
			// BuildPlan only produces valid configs, so this is a bug. The
			// proxy keeps its previous config.
			return reconcile.Result{}, fmt.Errorf("apply config: %w", err)
		}
		r.applied, r.lastApplied = true, plan.File
		log.Info("applied TokenBudgets to the proxy",
			"teams", len(plan.File.Teams), "agents", len(plan.File.Agents), "conflicts", len(plan.Conflicts))
	}

	interval := r.StatusInterval
	if interval <= 0 {
		interval = DefaultStatusInterval
	}

	// 2. Actual state → status, so `kubectl get tokenbudgets` shows it. Only
	// the leader writes; the others check again later, in case they become it.
	if r.IsLeader != nil && !r.IsLeader() {
		return reconcile.Result{RequeueAfter: interval}, nil
	}
	snap, err := r.Target.Snapshot(ctx)
	if err != nil {
		// Keep the old status rather than write wrong numbers; retried with backoff.
		return reconcile.Result{}, fmt.Errorf("read usage: %w", err)
	}
	var errs []error
	for i := range list.Items {
		tb := &list.Items[i]
		if tb.DeletionTimestamp != nil {
			continue
		}
		nn := types.NamespacedName{Namespace: tb.Namespace, Name: tb.Name}
		want := desiredStatus(tb, plan.Conflicts[nn], snap)
		if equality.Semantic.DeepEqual(tb.Status, want) {
			continue // nothing changed: do not write
		}
		tb.Status = want
		if err := r.Status().Update(ctx, tb); err != nil && !apierrors.IsNotFound(err) {
			// A conflict means someone changed the object meanwhile; the
			// returned error makes controller-runtime retry with backoff.
			errs = append(errs, fmt.Errorf("update status of %s: %w", nn, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: interval}, nil
}

// desiredStatus computes what tb's status should say now.
func desiredStatus(tb *budgetv1.TokenBudget, conflict string, snap meter.Snapshot) budgetv1.TokenBudgetStatus {
	st := budgetv1.TokenBudgetStatus{
		ObservedGeneration: tb.Generation,
		Conditions:         slices.Clone(tb.Status.Conditions),
	}
	if st.Conditions == nil {
		st.Conditions = []metav1.Condition{}
	}

	if conflict != "" {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type:               budgetv1.ConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             budgetv1.ReasonConflict,
			Message:            conflict + "; this TokenBudget is not enforced and its agents are refused",
			ObservedGeneration: tb.Generation,
		})
		return st
	}

	team := TeamID(tb)
	for _, u := range snap.Teams {
		if u.Name == team {
			st.Used = u.Used
			if u.ResetsAt != nil {
				resetsAt := metav1.NewTime(*u.ResetsAt)
				st.ResetsAt = &resetsAt
			}
		}
	}
	st.Remaining = max(0, tb.Spec.Limit-st.Used)

	prefix := tb.Namespace + "/"
	for _, u := range snap.Agents {
		if u.Team == team {
			st.Agents = append(st.Agents, budgetv1.AgentUsage{Name: strings.TrimPrefix(u.Name, prefix), Used: u.Used})
		}
	}
	slices.SortFunc(st.Agents, func(a, b budgetv1.AgentUsage) int { return cmp.Compare(a.Name, b.Name) })

	meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type:               budgetv1.ConditionReady,
		Status:             metav1.ConditionTrue,
		Reason:             budgetv1.ReasonApplied,
		Message:            "enforced by the proxy",
		ObservedGeneration: tb.Generation,
	})
	return st
}

// SetupWithManager registers the controller. Every create, delete, or spec
// change (generation change) of any TokenBudget triggers one reconcile of all
// of them; status-only changes — including our own writes — do not.
//
// One extra event is sent at start, so the proxy gets a config (possibly
// empty) even in a cluster without any TokenBudget.
//
// The controller runs on every replica, leader or not (NeedLeaderElection
// false): each replica must apply the config to its own memory. Only status
// writes wait for leadership (IsLeader).
func (r *TokenBudgetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toAll := func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{allBudgets}
	}
	kick := make(chan event.GenericEvent, 1)
	kick <- event.GenericEvent{Object: &budgetv1.TokenBudget{}}

	if err := ctrl.NewControllerManagedBy(mgr).
		Named("tokenbudget").
		Watches(&budgetv1.TokenBudget{},
			handler.EnqueueRequestsFromMapFunc(toAll),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesRawSource(source.Channel(kick, handler.EnqueueRequestsFromMapFunc(toAll))).
		WithOptions(controller.Options{NeedLeaderElection: new(false)}).
		Complete(r); err != nil {
		return fmt.Errorf("set up TokenBudget controller: %w", err)
	}
	return nil
}
