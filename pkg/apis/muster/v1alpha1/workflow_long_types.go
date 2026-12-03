package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// WorkflowWait makes a run wait until a condition holds or a signal
// arrives. The run holds nothing while it waits: it is checked again at the
// next interval, when a signal arrives, and once more at its deadline, when
// the step fails as timed out unless it allows failure. The step's result
// is {satisfied, timedOut, checks, since}. A wait needs until or signal,
// and until when it has steps; muster checks that when it reads the
// Workflow.
type WorkflowWait struct {
	// Steps are read steps (tool calls) run on every check; their results
	// are visible as .results.<id> like other steps'.
	// +kubebuilder:validation:MaxItems=20
	Steps []WorkflowNestedStep `json:"steps,omitempty" yaml:"steps,omitempty"`

	// Every is how often to check, a Go duration of at least 10s. Defaults
	// to 1m when steps are set; without steps the wait checks when its
	// signal arrives and at its deadline.
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	Every string `json:"every,omitempty" yaml:"every,omitempty"`

	// Signal names a signal (core_workflow_run_signal): a check happens at
	// once when it arrives. Without until, the wait is over once a signal
	// of this name arrives that no earlier wait took.
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_]+$"
	// +kubebuilder:validation:MaxLength=63
	Signal string `json:"signal,omitempty" yaml:"signal,omitempty"`

	// Until is a Go template that renders true when the wait is over. It
	// sees .input, .results, .vars, .signals and, in a repeat body,
	// .repeat.
	Until string `json:"until,omitempty" yaml:"until,omitempty"`

	// Event makes the wait subscribe to an MCP event type: it is over
	// when an occurrence arrives for which until holds (any occurrence
	// without until), its templates seeing it as .event. A wait on an
	// event has no steps, every or signal.
	Event *WorkflowEvent `json:"event,omitempty" yaml:"event,omitempty"`

	// Timeout bounds the wait, a Go duration (such as 30m or 720h).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	Timeout string `json:"timeout" yaml:"timeout"`
}

// WorkflowRepeat runs a body of steps, then evaluates until, until it
// holds, at most max rounds; the step fails when until does not hold after
// the last. .repeat.round (from 1) is available in the body and in until.
// Each round clears the body's previous results. The step's result is
// {rounds, satisfied}.
type WorkflowRepeat struct {
	// Steps is the body.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	Steps []WorkflowRepeatStep `json:"steps" yaml:"steps"`

	// Until is a Go template that renders true when the repeat is over.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Until string `json:"until" yaml:"until"`

	// Max bounds the rounds.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	Max int `json:"max" yaml:"max"`
}

// WorkflowRepeatStep is a step in a repeat body: a tool call, a wait, a
// child workflow or an end. It holds no repeat, forEach or parallel step,
// which keeps the CRD schema structural (non-recursive).
// +kubebuilder:validation:XValidation:rule="(has(self.tool) ? 1 : 0) + (has(self.wait) ? 1 : 0) + (has(self.workflow) ? 1 : 0) + (has(self.end) && self.end ? 1 : 0) == 1",message="exactly one of tool, wait, workflow or end must be set"
type WorkflowRepeatStep struct {
	// ID is the unique identifier for this step within the workflow.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_-]+$"
	// +kubebuilder:validation:MaxLength=63
	ID string `json:"id" yaml:"id"`

	// Tool specifies the name of the tool to execute.
	Tool string `json:"tool,omitempty" yaml:"tool,omitempty"`

	// Args provides the tool's arguments, or the child workflow's input
	// (supports templating).
	Args map[string]apiextensionsv1.JSON `json:"args,omitempty" yaml:"args,omitempty"`

	// Condition defines an optional condition that determines whether this
	// step runs.
	Condition *WorkflowCondition `json:"condition,omitempty" yaml:"condition,omitempty"`

	// Paginate makes a tool step follow the tool's pages (see
	// WorkflowStep.paginate).
	Paginate *WorkflowPaginate `json:"paginate,omitempty" yaml:"paginate,omitempty"`

	// JQ reshapes a tool step's result before it is stored (see
	// WorkflowStep.jq).
	JQ string `json:"jq,omitempty" yaml:"jq,omitempty"`

	// DryRun is the result a dry run takes for a tool step when it holds its
	// write (see WorkflowStep.dryRun). Only valid with tool.
	// +kubebuilder:validation:XPreserveUnknownFields
	DryRun *apiextensionsv1.JSON `json:"dryRun,omitempty" yaml:"dryRun,omitempty"`

	// Wait makes the run wait (see WorkflowStep.wait).
	Wait *WorkflowWait `json:"wait,omitempty" yaml:"wait,omitempty"`

	// Workflow starts a child run of the named workflow and waits until it
	// ends (see WorkflowStep.workflow).
	// +kubebuilder:validation:MinLength=1
	Workflow string `json:"workflow,omitempty" yaml:"workflow,omitempty"`

	// Subject is what the child run is about (templated).
	Subject string `json:"subject,omitempty" yaml:"subject,omitempty"`

	// End ends the run here as completed (see WorkflowStep.end).
	End bool `json:"end,omitempty" yaml:"end,omitempty"`

	// Output indicates whether this step's result is included in the
	// workflow's returned document.
	Output *bool `json:"output,omitempty" yaml:"output,omitempty"`

	// Store is a deprecated alias for Output, kept for backwards
	// compatibility. Prefer Output.
	// +kubebuilder:default=false
	Store bool `json:"store,omitempty" yaml:"store,omitempty"`

	// AllowFailure defines if in case of an error the run goes on.
	// +kubebuilder:default=false
	AllowFailure bool `json:"allowFailure,omitempty" yaml:"allowFailure,omitempty"`

	// Description provides human-readable documentation for this step's
	// purpose.
	// +kubebuilder:validation:MaxLength=500
	Description string `json:"description,omitempty" yaml:"description,omitempty"`
}

// WorkflowCancelWhen cancels a run when until holds. It is checked between
// steps (once every has passed since the last check, when steps are set)
// and whenever a waiting or queued run wakes; every also bounds how long a
// waiting run sleeps. The run's onCancel steps run before it ends as
// cancelled.
type WorkflowCancelWhen struct {
	// Steps are read steps (tool calls) run on every check.
	// +kubebuilder:validation:MaxItems=20
	Steps []WorkflowNestedStep `json:"steps,omitempty" yaml:"steps,omitempty"`

	// Every is how often to check, a Go duration of at least 10s. Defaults
	// to 1m when steps are set.
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	Every string `json:"every,omitempty" yaml:"every,omitempty"`

	// Until is a Go template that renders true when the run is to be
	// cancelled.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Until string `json:"until" yaml:"until"`

	// Event makes cancelWhen subscribe to an MCP event type: until is
	// checked for each occurrence, which it sees as .event. cancelWhen on
	// an event has no steps or every.
	Event *WorkflowEvent `json:"event,omitempty" yaml:"event,omitempty"`
}
