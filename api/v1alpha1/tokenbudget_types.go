package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AgentSpec is one AI agent that spends the team's budget.
type AgentSpec struct {
	// Name of the agent, unique within the namespace.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9._-]{0,61}[a-z0-9])?$`
	Name string `json:"name"`

	// Owner is the person or team responsible for this agent. Required:
	// every agent needs someone to call when it overspends.
	// +kubebuilder:validation:MinLength=1
	Owner string `json:"owner"`

	// Limit is the agent's own token budget (input + output). If it is not
	// set, only the team's budget applies.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Limit *int64 `json:"limit,omitempty"`

	// KeySHA256 is the SHA-256 (lowercase hex) of the agent's virtual key.
	// The key itself is never stored. Create one with `proxy keygen`.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	KeySHA256 string `json:"keySHA256"`
}

// BudgetPeriod says when a budget starts again from zero.
// +kubebuilder:validation:Enum=Day;Month
type BudgetPeriod string

// The periods a TokenBudget can have.
const (
	PeriodDay   BudgetPeriod = "Day"   // every day at 00:00 UTC
	PeriodMonth BudgetPeriod = "Month" // on the 1st of every month at 00:00 UTC
)

// TokenBudgetSpec is the budget of one team and the agents that spend it.
type TokenBudgetSpec struct {
	// Limit is the number of tokens (input + output) the whole team may use.
	// +kubebuilder:validation:Minimum=0
	Limit int64 `json:"limit"`

	// Period makes the team's budget, and its agents' own limits, start again
	// from zero every Day or every Month (UTC). If it is not set, the budget
	// never refills. Changing it starts the counters from zero.
	// +optional
	Period BudgetPeriod `json:"period,omitempty"`

	// Agents that spend this budget.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=200
	// +optional
	Agents []AgentSpec `json:"agents,omitempty"`
}

// AgentUsage is how many tokens one agent has used.
type AgentUsage struct {
	Name string `json:"name"`
	Used int64  `json:"used"`
}

// TokenBudgetStatus is what the proxy reports back.
type TokenBudgetStatus struct {
	// Used is the number of tokens the team has used so far.
	// +optional
	Used int64 `json:"used"`

	// Remaining is Limit - Used, never below zero.
	// +optional
	Remaining int64 `json:"remaining"`

	// ResetsAt is when Used starts again from zero; only set when the budget
	// has a period.
	// +optional
	ResetsAt *metav1.Time `json:"resetsAt,omitempty"`

	// Agents is the usage of each agent.
	// +listType=map
	// +listMapKey=name
	// +optional
	Agents []AgentUsage `json:"agents,omitempty"`

	// ObservedGeneration is the spec generation the proxy has applied.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions: "Ready" is True when the proxy enforces this budget.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// TokenBudget declares a team's token budget and its AI agents.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=tb
// +kubebuilder:printcolumn:name="Limit",type=integer,JSONPath=`.spec.limit`
// +kubebuilder:printcolumn:name="Period",type=string,JSONPath=`.spec.period`
// +kubebuilder:printcolumn:name="Used",type=integer,JSONPath=`.status.used`
// +kubebuilder:printcolumn:name="Remaining",type=integer,JSONPath=`.status.remaining`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type TokenBudget struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TokenBudgetSpec   `json:"spec"`
	Status TokenBudgetStatus `json:"status,omitempty"`
}

// TokenBudgetList is a list of TokenBudgets.
//
// +kubebuilder:object:root=true
type TokenBudgetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TokenBudget `json:"items"`
}

// ConditionReady is the condition type that says whether the proxy enforces
// this budget.
const ConditionReady = "Ready"

// Reasons for the Ready condition.
const (
	ReasonApplied  = "Applied"  // the proxy enforces this budget
	ReasonConflict = "Conflict" // an agent name or key is already used by another TokenBudget
)
