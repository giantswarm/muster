package api

import (
	"fmt"
	"strings"
)

// Bounds of a workflow's subscriptions and concurrency limits, as the CRD
// caps them.
const (
	MaxWorkflowSubscriptions = 20
	MaxConcurrencyLimits     = 10
	MaxConcurrency           = 10000
)

// WorkflowSubscription starts a run for each new occurrence of an MCP event
// type (an entry of subscriptions). Its templates see the occurrence as
// .event (eventId, name, timestamp, data).
type WorkflowSubscription struct {
	// Event is the event type, as events/list names it for the namespace's
	// organization principal.
	Event string `yaml:"event" json:"event"`
	// Arguments are the subscription's arguments.
	Arguments map[string]interface{} `yaml:"arguments,omitempty" json:"arguments,omitempty"`
	// When is a template that renders true for an occurrence that starts a
	// run; every occurrence does without it.
	When string `yaml:"when,omitempty" json:"when,omitempty"`
	// Subject is a template naming what the run is about: an occurrence
	// whose subject an open run of the workflow has goes to that run.
	Subject string `yaml:"subject,omitempty" json:"subject,omitempty"`
	// Args are the run's input (templated).
	Args map[string]interface{} `yaml:"args,omitempty" json:"args,omitempty"`
}

// WorkflowConcurrency is a concurrency limit: at most Max runs whose Key
// renders alike run at once. An empty key does not limit.
type WorkflowConcurrency struct {
	// Key is a template over .input.
	Key string `yaml:"key" json:"key"`
	Max int    `yaml:"max" json:"max"`
}

// WorkflowEvent names an MCP event type a wait or cancelWhen subscribes
// to, as whoever started the run; its arguments are templates.
type WorkflowEvent struct {
	Name      string                 `yaml:"name" json:"name"`
	Arguments map[string]interface{} `yaml:"arguments,omitempty" json:"arguments,omitempty"`
}

// ErrSubscriptionsNeedOrganization is the refusal of subscriptions outside
// a namespace with an organization principal.
const ErrSubscriptionsNeedOrganization = "subscriptions are valid only in a namespace with an organization principal, which muster subscribes and runs as"

// ValidateWorkflowNamespace checks what a workflow may do in its
// namespace: subscriptions need one with an organization principal.
func ValidateWorkflowNamespace(wf *Workflow, organization bool) error {
	if len(wf.Subscriptions) > 0 && !organization {
		return fmt.Errorf("%s; namespace %q has none", ErrSubscriptionsNeedOrganization, wf.Namespace)
	}
	return nil
}

// validateEvents checks a workflow's subscriptions, concurrency and
// cancelWhen's event; its event waits are checked with the other waits.
func validateEvents(wf *Workflow) error {
	if len(wf.Subscriptions) > MaxWorkflowSubscriptions {
		return fmt.Errorf("subscriptions: at most %d, this workflow has %d", MaxWorkflowSubscriptions, len(wf.Subscriptions))
	}
	for i, sub := range wf.Subscriptions {
		label := fmt.Sprintf("subscriptions[%d]", i)
		if sub.Event == "" {
			return fmt.Errorf("%s: event is required", label)
		}
	}
	if len(wf.Concurrency) > MaxConcurrencyLimits {
		return fmt.Errorf("concurrency: at most %d limits, this workflow has %d", MaxConcurrencyLimits, len(wf.Concurrency))
	}
	for i, c := range wf.Concurrency {
		label := fmt.Sprintf("concurrency[%d]", i)
		switch {
		case strings.TrimSpace(c.Key) == "":
			return fmt.Errorf("%s: key is required", label)
		case c.Max < 1 || c.Max > MaxConcurrency:
			return fmt.Errorf("%s: max must be between 1 and %d, got %d", label, MaxConcurrency, c.Max)
		}
	}
	if c := wf.CancelWhen; c != nil && c.Event != nil {
		if err := validateEvent("cancelWhen", c.Event); err != nil {
			return err
		}
		if len(c.Steps) > 0 || c.Every != "" {
			return fmt.Errorf("cancelWhen: an event excludes steps and every: until is checked for each occurrence")
		}
	}
	return nil
}

// validateEventWait checks a wait on an event.
func validateEventWait(label string, w *WorkflowWait) error {
	if err := validateEvent(label, w.Event); err != nil {
		return err
	}
	if len(w.Steps) > 0 || w.Every != "" || w.Signal != "" {
		return fmt.Errorf("%s: an event excludes steps, every and signal: the wait checks each occurrence", label)
	}
	return nil
}

// validateEvent checks the event of a wait or cancelWhen.
func validateEvent(label string, e *WorkflowEvent) error {
	if e.Name == "" {
		return fmt.Errorf("%s: event: name is required", label)
	}
	return nil
}
