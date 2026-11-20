// Package v1alpha1 contains the TokenBudget API: a team's token budget and the
// AI agents that spend it, declared as a Kubernetes resource.
//
// It depends only on k8s.io/apimachinery, so other programs can import it
// cheaply.
//
// +kubebuilder:object:generate=true
// +groupName=budget.agentbudget.dev
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is the API group and version of every type in this package.
	GroupVersion = schema.GroupVersion{Group: "budget.agentbudget.dev", Version: "v1alpha1"}

	// SchemeBuilder registers our types with a runtime.Scheme, so the
	// Kubernetes client knows how to read and write them. These package-level
	// variables are the standard Kubernetes API pattern; they are set once at
	// start and never changed.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the types in this group-version to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion, &TokenBudget{}, &TokenBudgetList{})
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}
