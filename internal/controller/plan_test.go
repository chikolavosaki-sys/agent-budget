package controller

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	budgetv1 "github.com/chikolavosaki-sys/agent-budget/api/v1alpha1"
	"github.com/chikolavosaki-sys/agent-budget/internal/agents"
)

var t0 = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func budget(ns, name string, age int, limit int64, as ...budgetv1.AgentSpec) budgetv1.TokenBudget {
	return budgetv1.TokenBudget{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         ns,
			Name:              name,
			CreationTimestamp: metav1.NewTime(t0.Add(time.Duration(age) * time.Minute)),
		},
		Spec: budgetv1.TokenBudgetSpec{Limit: limit, Agents: as},
	}
}

func readyBudget(tb budgetv1.TokenBudget) budgetv1.TokenBudget {
	tb.Status.Conditions = []metav1.Condition{{Type: budgetv1.ConditionReady, Status: metav1.ConditionTrue, Reason: budgetv1.ReasonApplied}}
	return tb
}

func agent(name, key string) budgetv1.AgentSpec {
	return budgetv1.AgentSpec{Name: name, Owner: "o", KeySHA256: agents.HashKey(key)}
}

func TestBuildPlanKeepsPeriod(t *testing.T) {
	daily := budget("pay", "daily", 0, 100, agent("bot", "k1"))
	daily.Spec.Period = budgetv1.PeriodDay
	plan := BuildPlan([]budgetv1.TokenBudget{daily, budget("pay", "forever", 1, 100, agent("bot2", "k2"))})
	got := map[string]string{}
	for _, tm := range plan.File.Teams {
		got[tm.Name] = tm.Period
	}
	if got["pay/daily"] != "Day" || got["pay/forever"] != "" {
		t.Errorf("periods = %v, want pay/daily Day and pay/forever empty", got)
	}
}

func TestBuildPlan(t *testing.T) {
	deleting := budget("ns", "gone", 0, 5, agent("ghost", "k-ghost"))
	now := metav1.NewTime(t0)
	deleting.DeletionTimestamp = &now

	tests := []struct {
		name          string
		items         []budgetv1.TokenBudget
		wantTeams     []string
		wantAgents    []string
		wantConflicts map[string]string // "ns/name" → part of the reason
	}{
		{
			name:  "empty",
			items: nil,
		},
		{
			name: "two teams in two namespaces",
			items: []budgetv1.TokenBudget{
				budget("pay", "payments", 0, 100, agent("bot", "k1")),
				budget("search", "search", 1, 50, agent("bot", "k2")), // same agent name, other namespace: fine
			},
			wantTeams:  []string{"pay/payments", "search/search"},
			wantAgents: []string{"pay/bot", "search/bot"},
		},
		{
			name: "same agent name in one namespace: newer budget loses",
			items: []budgetv1.TokenBudget{
				budget("pay", "newer", 5, 100, agent("bot", "k2")),
				budget("pay", "older", 1, 100, agent("bot", "k1")),
			},
			wantTeams:     []string{"pay/older"},
			wantAgents:    []string{"pay/bot"},
			wantConflicts: map[string]string{"pay/newer": "already defined in TokenBudget pay/older"},
		},
		{
			name: "same key in two namespaces: newer budget loses",
			items: []budgetv1.TokenBudget{
				budget("a", "first", 1, 100, agent("bot", "shared")),
				budget("b", "second", 2, 100, agent("other", "shared")),
			},
			wantTeams:     []string{"a/first"},
			wantAgents:    []string{"a/bot"},
			wantConflicts: map[string]string{"b/second": "same key as agent a/bot"},
		},
		{
			name: "same key twice inside one budget",
			items: []budgetv1.TokenBudget{
				budget("a", "dup", 1, 100, agent("x", "k"), agent("y", "k")),
			},
			wantConflicts: map[string]string{"a/dup": `agents "x" and "y" use the same key`},
		},
		{
			name: "a conflicting budget is left out completely",
			items: []budgetv1.TokenBudget{
				budget("a", "good", 1, 100, agent("bot", "k1")),
				budget("a", "bad", 2, 100, agent("fine", "k9"), agent("bot", "k2")),
			},
			wantTeams:     []string{"a/good"},
			wantAgents:    []string{"a/bot"},
			wantConflicts: map[string]string{"a/bad": "already defined"},
		},
		{
			name: "an enforced budget beats an older one that is not enforced yet",
			items: []budgetv1.TokenBudget{
				budget("a", "older-new", 0, 1, agent("bot", "k2")),
				readyBudget(budget("a", "running", 5, 1, agent("bot", "k1"))),
			},
			wantTeams:     []string{"a/running"},
			wantAgents:    []string{"a/bot"},
			wantConflicts: map[string]string{"a/older-new": "already defined in TokenBudget a/running"},
		},
		{
			name: "same second: the enforced one keeps its key (copycat case)",
			items: []budgetv1.TokenBudget{
				budget("a", "copycat", 1, 1, agent("thief", "k1")),
				readyBudget(budget("a", "payments", 1, 1, agent("bot", "k1"))),
			},
			wantTeams:     []string{"a/payments"},
			wantAgents:    []string{"a/bot"},
			wantConflicts: map[string]string{"a/copycat": "same key as agent a/bot"},
		},
		{
			name:  "budget being deleted is ignored",
			items: []budgetv1.TokenBudget{deleting},
		},
		{
			name: "same creation time: ordered by name",
			items: []budgetv1.TokenBudget{
				budget("a", "zeta", 1, 1, agent("bot", "k1")),
				budget("a", "alpha", 1, 1, agent("bot", "k2")),
			},
			wantTeams:     []string{"a/alpha"},
			wantAgents:    []string{"a/bot"},
			wantConflicts: map[string]string{"a/zeta": "already defined in TokenBudget a/alpha"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := BuildPlan(tt.items)

			var teams, agentNames []string
			for _, tm := range plan.File.Teams {
				teams = append(teams, tm.Name)
			}
			for _, a := range plan.File.Agents {
				agentNames = append(agentNames, a.Name)
			}
			if strings.Join(teams, ",") != strings.Join(tt.wantTeams, ",") {
				t.Errorf("teams = %v, want %v", teams, tt.wantTeams)
			}
			if strings.Join(agentNames, ",") != strings.Join(tt.wantAgents, ",") {
				t.Errorf("agents = %v, want %v", agentNames, tt.wantAgents)
			}
			if len(plan.Conflicts) != len(tt.wantConflicts) {
				t.Fatalf("conflicts = %v, want %v", plan.Conflicts, tt.wantConflicts)
			}
			for nn, want := range tt.wantConflicts {
				ns, name, _ := strings.Cut(nn, "/")
				got := plan.Conflicts[types.NamespacedName{Namespace: ns, Name: name}]
				if !strings.Contains(got, want) {
					t.Errorf("conflict for %s = %q, want it to contain %q", nn, got, want)
				}
			}
			// Whatever BuildPlan produces must be accepted by the proxy.
			if _, err := agents.FromFile(plan.File); err != nil {
				t.Errorf("plan is not a valid config: %v", err)
			}
		})
	}
}
