package workflow

import (
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/giantswarm/muster/v5/internal/api"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// A workflow's subscriptions and concurrency, and the events of its waits
// and cancelWhen, converted between the CRD, the API and the structured
// arguments of core_workflow_create.

// eventsFromCRD copies a CRD spec's subscriptions and concurrency to wf.
func (a *Adapter) eventsFromCRD(spec *musterv1alpha1.WorkflowSpec, wf *api.Workflow) {
	for _, sub := range spec.Subscriptions {
		wf.Subscriptions = append(wf.Subscriptions, api.WorkflowSubscription{
			Event: sub.Event, Arguments: a.optionalMap(sub.Arguments), When: sub.When,
			Subject: sub.Subject, Args: a.optionalMap(sub.Args),
		})
	}
	for _, c := range spec.Concurrency {
		wf.Concurrency = append(wf.Concurrency, api.WorkflowConcurrency{Key: c.Key, Max: c.Max})
	}
}

// eventsToCRD copies a workflow's subscriptions and concurrency to spec.
func (a *Adapter) eventsToCRD(wf *api.Workflow, spec *musterv1alpha1.WorkflowSpec) {
	for _, sub := range wf.Subscriptions {
		spec.Subscriptions = append(spec.Subscriptions, musterv1alpha1.WorkflowSubscription{
			Event: sub.Event, Arguments: a.convertToRawExtensionMap(sub.Arguments), When: sub.When,
			Subject: sub.Subject, Args: a.convertToRawExtensionMap(sub.Args),
		})
	}
	for _, c := range wf.Concurrency {
		spec.Concurrency = append(spec.Concurrency, musterv1alpha1.WorkflowConcurrency{Key: c.Key, Max: c.Max})
	}
}

// eventFromCRD converts the event of a wait or cancelWhen.
func (a *Adapter) eventFromCRD(e *musterv1alpha1.WorkflowEvent) *api.WorkflowEvent {
	if e == nil {
		return nil
	}
	return &api.WorkflowEvent{Name: e.Name, Arguments: a.optionalMap(e.Arguments)}
}

// optionalMap converts CRD values, nil for none.
func (a *Adapter) optionalMap(m map[string]apiextensionsv1.JSON) map[string]interface{} {
	if len(m) == 0 {
		return nil
	}
	return a.convertRawExtensionMap(m)
}

// eventToCRD converts the event of a wait or cancelWhen to the CRD's.
func (a *Adapter) eventToCRD(e *api.WorkflowEvent) *musterv1alpha1.WorkflowEvent {
	if e == nil {
		return nil
	}
	return &musterv1alpha1.WorkflowEvent{Name: e.Name, Arguments: a.convertToRawExtensionMap(e.Arguments)}
}

// fieldSubscriptions is the structured argument the core_workflow tools
// refuse: they write muster's namespace, which has no organization
// principal.
const fieldSubscriptions = "subscriptions"

// refuseSubscriptions refuses structured arguments that carry
// subscriptions.
func refuseSubscriptions(args map[string]interface{}) error {
	if _, ok := args[fieldSubscriptions]; ok {
		return fmt.Errorf("%s; core_workflow_create, _update and _validate are for muster's namespace, which has none", api.ErrSubscriptionsNeedOrganization)
	}
	return nil
}

// subscriptionsRefusal answers a core_workflow_create, _update or _validate
// call whose arguments carry subscriptions with why, before the strict
// request decoder would call the field unknown; nil for any other call.
func subscriptionsRefusal(toolName string, args map[string]interface{}) *api.CallToolResult {
	switch toolName {
	case "workflow_create", "workflow_update", "workflow_validate":
		if err := refuseSubscriptions(args); err != nil {
			return &api.CallToolResult{Content: []interface{}{err.Error()}, IsError: true}
		}
	}
	return nil
}

// convertEvents reads a structured workflow's concurrency, and refuses its
// subscriptions.
func convertEvents(args map[string]interface{}, wf *api.Workflow) error {
	if err := refuseSubscriptions(args); err != nil {
		return err
	}
	raw, ok := args["concurrency"]
	if !ok {
		return nil
	}
	list, ok := raw.([]interface{})
	if !ok {
		return fmt.Errorf("concurrency must be a list of {key, max}")
	}
	for i, item := range list {
		obj, ok := item.(map[string]interface{})
		if !ok {
			return fmt.Errorf("concurrency[%d] must be an object", i)
		}
		c := api.WorkflowConcurrency{}
		if err := optionalStringField(obj, "key", &c.Key); err != nil {
			return fmt.Errorf("concurrency[%d]: %w", i, err)
		}
		limit, err := boundedInt(obj, "max", api.MaxConcurrency)
		if err != nil {
			return fmt.Errorf("concurrency[%d]: %w", i, err)
		}
		c.Max = limit
		wf.Concurrency = append(wf.Concurrency, c)
	}
	return nil
}

// convertEvent reads the optional event of a structured wait or
// cancelWhen.
func convertEvent(obj map[string]interface{}) (*api.WorkflowEvent, error) {
	raw, ok := obj["event"]
	if !ok {
		return nil, nil
	}
	m, ok := raw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("event must be an object with a name and arguments")
	}
	e := &api.WorkflowEvent{}
	if err := optionalStringField(m, "name", &e.Name); err != nil {
		return nil, fmt.Errorf("event: %w", err)
	}
	if args, ok := m["arguments"]; ok {
		if e.Arguments, ok = args.(map[string]interface{}); !ok {
			return nil, fmt.Errorf("event: arguments must be an object")
		}
	}
	return e, nil
}
