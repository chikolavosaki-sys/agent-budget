// Package controller turns TokenBudget objects in Kubernetes into the live
// config of the proxy, and writes the proxy's token usage back into their
// status.
package controller

import (
	"cmp"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"

	budgetv1 "github.com/chikolavosaki-sys/agent-budget/api/v1alpha1"
	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
)

// Plan is the config built from all TokenBudgets, plus the budgets that could
// not be applied.
type Plan struct {
	File agents.File
	// Conflicts maps a TokenBudget that was NOT applied to the reason.
	Conflicts map[types.NamespacedName]string
}

// TeamID is the team name the proxy uses for a TokenBudget: "namespace/name".
func TeamID(tb *budgetv1.TokenBudget) string {
	return tb.Namespace + "/" + tb.Name
}

// AgentID is the agent name the proxy uses: "namespace/agent". Agent names
// are unique per namespace.
func AgentID(namespace, agent string) string {
	return namespace + "/" + agent
}

// BuildPlan turns TokenBudgets into one proxy config. It is a pure function:
// same input, same output.
//
// Each TokenBudget is applied all-or-nothing. If one of its agents uses a name
// (in the same namespace) or a key that another TokenBudget already uses, the
// whole TokenBudget is left out and reported in Conflicts — its agents get 401
// (fail closed).
//
// Who wins a conflict, in this order:
//  1. a TokenBudget that is already enforced (status Ready=True), so adding a
//     bad TokenBudget can never break a working one — even after a restart,
//     because the status is stored in Kubernetes;
//  2. the older one (creationTimestamp, which has only 1-second precision);
//  3. the one whose namespace/name sorts first, so the result is always the same.
func BuildPlan(items []budgetv1.TokenBudget) Plan {
	sorted := make([]*budgetv1.TokenBudget, 0, len(items))
	for i := range items {
		if items[i].DeletionTimestamp == nil { // being deleted: ignore
			sorted = append(sorted, &items[i])
		}
	}
	slices.SortFunc(sorted, func(a, b *budgetv1.TokenBudget) int {
		if ea, eb := enforced(a), enforced(b); ea != eb {
			if ea {
				return -1
			}
			return 1
		}
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return cmp.Compare(TeamID(a), TeamID(b))
	})

	plan := Plan{Conflicts: map[types.NamespacedName]string{}}
	agentOwner := map[string]string{} // agent ID → team ID that has it
	keyOwner := map[string]string{}   // key hash → agent ID that has it

	for _, tb := range sorted {
		team := TeamID(tb)
		if reason := conflict(tb, agentOwner, keyOwner); reason != "" {
			plan.Conflicts[types.NamespacedName{Namespace: tb.Namespace, Name: tb.Name}] = reason
			continue
		}

		plan.File.Teams = append(plan.File.Teams, agents.Team{Name: team, Budget: tb.Spec.Limit, Period: string(tb.Spec.Period)})
		for _, a := range tb.Spec.Agents {
			id := AgentID(tb.Namespace, a.Name)
			agentOwner[id] = team
			keyOwner[a.KeySHA256] = id
			plan.File.Agents = append(plan.File.Agents, agents.Agent{
				Name:      id,
				Team:      team,
				Owner:     a.Owner,
				Budget:    a.Limit,
				KeySHA256: a.KeySHA256,
			})
		}
	}
	return plan
}

// enforced reports whether the proxy already enforces tb, per its status.
func enforced(tb *budgetv1.TokenBudget) bool {
	return meta.IsStatusConditionTrue(tb.Status.Conditions, budgetv1.ConditionReady)
}

// conflict returns why tb cannot be applied next to the budgets already
// accepted, or "" if it can.
func conflict(tb *budgetv1.TokenBudget, agentOwner, keyOwner map[string]string) string {
	ownKeys := map[string]string{}
	for _, a := range tb.Spec.Agents {
		id := AgentID(tb.Namespace, a.Name)
		if other, ok := agentOwner[id]; ok {
			return fmt.Sprintf("agent %q is already defined in TokenBudget %s", a.Name, other)
		}
		if other, ok := keyOwner[a.KeySHA256]; ok {
			return fmt.Sprintf("agent %q uses the same key as agent %s", a.Name, other)
		}
		if other, ok := ownKeys[a.KeySHA256]; ok {
			return fmt.Sprintf("agents %q and %q use the same key", other, a.Name)
		}
		ownKeys[a.KeySHA256] = a.Name
	}
	return ""
}
