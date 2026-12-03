package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// WorkflowSubscription starts a run of the Workflow for each new occurrence
// of an MCP event type (an entry of spec.subscriptions). It is valid only in
// a namespace with an organization principal: muster subscribes as that
// principal, and the runs act as it. Its templates see the occurrence as
// .event (eventId, name, timestamp, data).
type WorkflowSubscription struct {
	// Event is the event type, as events/list names it for the namespace's
	// organization principal.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Event string `json:"event" yaml:"event"`

	// Arguments are the subscription's arguments: everyone who names the
	// same event type with the same arguments shares one subscription.
	Arguments map[string]apiextensionsv1.JSON `json:"arguments,omitempty" yaml:"arguments,omitempty"`

	// When is a Go template that renders true for an occurrence that
	// starts a run; every occurrence does without it.
	When string `json:"when,omitempty" yaml:"when,omitempty"`

	// Subject is a Go template naming what the run is about. An
	// occurrence whose subject an open run of the Workflow has is
	// delivered to that run and starts none.
	// +kubebuilder:validation:MaxLength=1000
	Subject string `json:"subject,omitempty" yaml:"subject,omitempty"`

	// Args are the run's input (templated).
	Args map[string]apiextensionsv1.JSON `json:"args,omitempty" yaml:"args,omitempty"`
}

// WorkflowConcurrency is a concurrency limit of the Workflow's runs: at most
// Max of them that share Key run at once. Key renders from a run's input
// when the run is created; an empty key does not limit. A run a limit holds
// waits as queued and is admitted, oldest first, when an admitted run ends.
type WorkflowConcurrency struct {
	// Key is a Go template over .input.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1000
	Key string `json:"key" yaml:"key"`

	// Max is how many runs that share a key are admitted at once.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	Max int `json:"max" yaml:"max"`
}

// WorkflowEvent names an MCP event type a wait or cancelWhen subscribes to,
// as whoever started the run. Its arguments are templates, rendered from
// the run's state when the wait starts (when the run starts, for
// cancelWhen).
type WorkflowEvent struct {
	// Name is the event type, as events/list names it for the run's
	// starter.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name" yaml:"name"`

	// Arguments are the subscription's arguments (templated).
	Arguments map[string]apiextensionsv1.JSON `json:"arguments,omitempty" yaml:"arguments,omitempty"`
}
