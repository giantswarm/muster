package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// WorkflowForEach describes a loop over a list of items. The body is a list
// of sub-steps executed once per item; a body sub-step may itself be a
// forEach, one level deep.
type WorkflowForEach struct {
	// Items is a template expression that must resolve to an array, e.g.
	// "{{ .input.clusters }}". Each element is bound to the loop variable for
	// the duration of one iteration.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Items string `json:"items" yaml:"items"`

	// As is the loop variable name made available to the body as
	// "{{ .vars.<as> }}". Defaults to "item".
	// +kubebuilder:default=item
	As string `json:"as,omitempty" yaml:"as,omitempty"`

	// Parallelism is how many iterations may run at once. Unset, they run
	// one after another. Results, step records and the loop's per-iteration
	// records come out in item order either way.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	Parallelism int `json:"parallelism,omitempty" yaml:"parallelism,omitempty"`

	// Steps is the body executed for each item.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	Steps []WorkflowSubStep `json:"steps" yaml:"steps"`
}

// WorkflowNestedForEach is a forEach inside a forEach body. Its body is tool
// calls only.
type WorkflowNestedForEach struct {
	// Items is a template expression that must resolve to an array, typically
	// a result of an earlier sub-step of the outer iteration, e.g.
	// "{{ .results.clusters.items }}".
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Items string `json:"items" yaml:"items"`

	// As is the loop variable name made available to the body as
	// "{{ .vars.<as> }}". Defaults to "item"; it must differ from the outer
	// loop's.
	// +kubebuilder:default=item
	As string `json:"as,omitempty" yaml:"as,omitempty"`

	// Parallelism is how many iterations may run at once within one outer
	// iteration. The calls in flight at once are at most the outer
	// parallelism times this one.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	Parallelism int `json:"parallelism,omitempty" yaml:"parallelism,omitempty"`

	// Steps is the body executed for each item.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	Steps []WorkflowNestedStep `json:"steps" yaml:"steps"`
}

// WorkflowNestedStep is a tool-call step: in the body of a nested forEach,
// among the read steps of a wait or of cancelWhen, and in onCancel.
type WorkflowNestedStep struct {
	// ID is the unique identifier for this sub-step.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_-]+$"
	// +kubebuilder:validation:MaxLength=63
	ID string `json:"id" yaml:"id"`

	// Tool specifies the name of the tool to execute.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Tool string `json:"tool" yaml:"tool"`

	// Args provides arguments for the tool execution (supports templating).
	Args map[string]apiextensionsv1.JSON `json:"args,omitempty" yaml:"args,omitempty"`

	// Condition defines an optional condition that determines whether this sub-step should execute.
	Condition *WorkflowCondition `json:"condition,omitempty" yaml:"condition,omitempty"`

	// Paginate makes the sub-step follow the tool's pages (see
	// WorkflowStep.paginate).
	Paginate *WorkflowPaginate `json:"paginate,omitempty" yaml:"paginate,omitempty"`

	// JQ reshapes the sub-step's result before it is stored (see
	// WorkflowStep.jq).
	JQ string `json:"jq,omitempty" yaml:"jq,omitempty"`

	// DryRun is the result a dry run takes for this step when it holds its
	// write (see WorkflowStep.dryRun).
	// +kubebuilder:validation:XPreserveUnknownFields
	DryRun *apiextensionsv1.JSON `json:"dryRun,omitempty" yaml:"dryRun,omitempty"`

	// Output indicates whether this sub-step's result is included in the
	// workflow's returned document. The result is always referenceable by
	// later steps regardless of this flag.
	Output *bool `json:"output,omitempty" yaml:"output,omitempty"`

	// Store is a deprecated alias for Output, kept for backwards compatibility.
	// Prefer Output.
	// +kubebuilder:default=false
	Store bool `json:"store,omitempty" yaml:"store,omitempty"`

	// AllowFailure defines if in case of an error execution continues.
	// +kubebuilder:default=false
	AllowFailure bool `json:"allowFailure,omitempty" yaml:"allowFailure,omitempty"`

	// Description provides human-readable documentation for this sub-step's purpose.
	// +kubebuilder:validation:MaxLength=500
	Description string `json:"description,omitempty" yaml:"description,omitempty"`
}
