package workflow

import (
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/jq"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// The steps that make a run wait, loop, start a child or end -- wait,
// repeat, workflow and end -- and cancelWhen and onCancel, converted
// between the CRD, the API and the structured arguments of
// core_workflow_create.

// Field names of those steps.
const (
	fieldUntil    = "until"
	fieldWorkflow = "workflow"
)

// longStepFromCRD copies a CRD step's wait, repeat, workflow, subject and
// end to step.
func (a *Adapter) longStepFromCRD(wait *musterv1alpha1.WorkflowWait, repeat *musterv1alpha1.WorkflowRepeat, step *api.WorkflowStep) {
	if wait != nil {
		step.Wait = &api.WorkflowWait{
			Steps:   a.readStepsFromCRD(wait.Steps),
			Every:   wait.Every,
			Signal:  wait.Signal,
			Until:   wait.Until,
			Timeout: wait.Timeout,
			Event:   a.eventFromCRD(wait.Event),
		}
	}
	if repeat != nil {
		body := make([]api.WorkflowStep, 0, len(repeat.Steps))
		for _, s := range repeat.Steps {
			b := api.WorkflowStep{
				ID: s.ID, Tool: s.Tool, Args: a.convertRawExtensionMap(s.Args), Paginate: convertPaginateFromCRD(s.Paginate),
				JQ: s.JQ, Workflow: s.Workflow, Subject: s.Subject, End: s.End, Output: s.Output, Store: s.Store,
				AllowFailure: s.AllowFailure, Description: s.Description, DryRun: a.convertRawExtension(s.DryRun),
			}
			if s.Condition != nil {
				b.Condition = a.convertWorkflowCondition(s.Condition)
			}
			a.longStepFromCRD(s.Wait, nil, &b)
			body = append(body, b)
		}
		step.Repeat = &api.WorkflowRepeat{Steps: body, Until: repeat.Until, Max: repeat.Max}
	}
}

// waitToCRD converts a wait to the CRD's.
func (a *Adapter) waitToCRD(wait *api.WorkflowWait) *musterv1alpha1.WorkflowWait {
	if wait == nil {
		return nil
	}
	return &musterv1alpha1.WorkflowWait{
		Steps:   a.readStepsToCRD(wait.Steps),
		Every:   wait.Every,
		Signal:  wait.Signal,
		Until:   wait.Until,
		Timeout: wait.Timeout,
		Event:   a.eventToCRD(wait.Event),
	}
}

// repeatToCRD converts a repeat to the CRD's.
func (a *Adapter) repeatToCRD(repeat *api.WorkflowRepeat) *musterv1alpha1.WorkflowRepeat {
	if repeat == nil {
		return nil
	}
	body := make([]musterv1alpha1.WorkflowRepeatStep, 0, len(repeat.Steps))
	for _, s := range repeat.Steps {
		b := musterv1alpha1.WorkflowRepeatStep{
			ID: s.ID, Tool: s.Tool, Args: a.convertToRawExtensionMap(s.Args), Paginate: convertPaginateToCRD(s.Paginate),
			JQ: s.JQ, Wait: a.waitToCRD(s.Wait), Workflow: s.Workflow, Subject: s.Subject, End: s.End,
			Output: s.Output, Store: s.Store, AllowFailure: s.AllowFailure, Description: s.Description,
			DryRun: a.optionalRawExtension(s.DryRun),
		}
		if s.Condition != nil {
			b.Condition = a.convertWorkflowConditionToCRD(s.Condition)
		}
		body = append(body, b)
	}
	return &musterv1alpha1.WorkflowRepeat{Steps: body, Until: repeat.Until, Max: repeat.Max}
}

// cancellingFromCRD copies a CRD spec's cancelWhen and onCancel to wf.
func (a *Adapter) cancellingFromCRD(spec *musterv1alpha1.WorkflowSpec, wf *api.Workflow) {
	if c := spec.CancelWhen; c != nil {
		wf.CancelWhen = &api.WorkflowCancelWhen{Steps: a.readStepsFromCRD(c.Steps), Every: c.Every, Until: c.Until, Event: a.eventFromCRD(c.Event)}
	}
	wf.OnCancel = a.readStepsFromCRD(spec.OnCancel)
	a.eventsFromCRD(spec, wf)
}

// cancellingToCRD copies a workflow's cancelWhen and onCancel to spec.
func (a *Adapter) cancellingToCRD(wf *api.Workflow, spec *musterv1alpha1.WorkflowSpec) {
	if c := wf.CancelWhen; c != nil {
		spec.CancelWhen = &musterv1alpha1.WorkflowCancelWhen{Steps: a.readStepsToCRD(c.Steps), Every: c.Every, Until: c.Until, Event: a.eventToCRD(c.Event)}
	}
	spec.OnCancel = a.readStepsToCRD(wf.OnCancel)
	a.eventsToCRD(wf, spec)
}

// readStepsFromCRD converts tool-call steps, nil for none.
func (a *Adapter) readStepsFromCRD(steps []musterv1alpha1.WorkflowNestedStep) []api.WorkflowSubStep {
	if len(steps) == 0 {
		return nil
	}
	return a.convertNestedSteps(steps)
}

// readStepsToCRD converts tool-call steps to the CRD's, nil for none.
func (a *Adapter) readStepsToCRD(steps []api.WorkflowSubStep) []musterv1alpha1.WorkflowNestedStep {
	if len(steps) == 0 {
		return nil
	}
	return a.convertNestedStepsToCRD(steps)
}

// convertLongStep reads a structured step's wait, repeat, workflow,
// subject and end into step.
func convertLongStep(m map[string]interface{}, step *api.WorkflowStep) error {
	if raw, ok := m["wait"]; ok {
		obj, ok := raw.(map[string]interface{})
		if !ok {
			return fmt.Errorf("wait must be an object")
		}
		wait := &api.WorkflowWait{}
		for key, dst := range map[string]*string{"every": &wait.Every, "signal": &wait.Signal, fieldUntil: &wait.Until, "timeout": &wait.Timeout} {
			if err := optionalStringField(obj, key, dst); err != nil {
				return fmt.Errorf("wait: %w", err)
			}
		}
		steps, err := optionalSubSteps(obj)
		if err != nil {
			return fmt.Errorf("wait: %w", err)
		}
		wait.Steps = steps
		if wait.Event, err = convertEvent(obj); err != nil {
			return fmt.Errorf("wait: %w", err)
		}
		step.Wait = wait
	}
	if raw, ok := m["repeat"]; ok {
		obj, ok := raw.(map[string]interface{})
		if !ok {
			return fmt.Errorf("repeat must be an object")
		}
		repeat := &api.WorkflowRepeat{}
		if err := optionalStringField(obj, fieldUntil, &repeat.Until); err != nil {
			return fmt.Errorf("repeat: %w", err)
		}
		maxRounds, err := boundedInt(obj, "max", api.MaxRepeatRounds)
		if err != nil {
			return fmt.Errorf("repeat: %w", err)
		}
		repeat.Max = maxRounds
		body, ok := obj[api.FieldSteps].([]interface{})
		if !ok || len(body) == 0 {
			return fmt.Errorf("repeat: steps is required and must contain at least one step")
		}
		if repeat.Steps, err = convertWorkflowSteps(body); err != nil {
			return fmt.Errorf("repeat: %w", err)
		}
		step.Repeat = repeat
	}
	for key, dst := range map[string]*string{fieldWorkflow: &step.Workflow, "subject": &step.Subject} {
		if err := optionalStringField(m, key, dst); err != nil {
			return err
		}
	}
	if raw, ok := m["end"]; ok {
		end, ok := raw.(bool)
		if !ok {
			return fmt.Errorf("end must be a boolean")
		}
		step.End = end
	}
	return nil
}

// convertCancelling reads a structured workflow's cancelWhen and onCancel.
func convertCancelling(args map[string]interface{}, wf *api.Workflow) error {
	if raw, ok := args["cancelWhen"]; ok {
		obj, ok := raw.(map[string]interface{})
		if !ok {
			return fmt.Errorf("cancelWhen must be an object")
		}
		c := &api.WorkflowCancelWhen{}
		for key, dst := range map[string]*string{"every": &c.Every, fieldUntil: &c.Until} {
			if err := optionalStringField(obj, key, dst); err != nil {
				return fmt.Errorf("cancelWhen: %w", err)
			}
		}
		steps, err := optionalSubSteps(obj)
		if err != nil {
			return fmt.Errorf("cancelWhen: %w", err)
		}
		c.Steps = steps
		if c.Event, err = convertEvent(obj); err != nil {
			return fmt.Errorf("cancelWhen: %w", err)
		}
		wf.CancelWhen = c
	}
	if raw, ok := args["onCancel"]; ok {
		list, ok := raw.([]interface{})
		if !ok {
			return fmt.Errorf("onCancel must be a list of steps")
		}
		steps, err := convertWorkflowSubSteps(list)
		if err != nil {
			return fmt.Errorf("onCancel: %w", err)
		}
		wf.OnCancel = steps
	}
	return nil
}

// optionalSubSteps reads the optional steps of a wait or cancelWhen.
func optionalSubSteps(obj map[string]interface{}) ([]api.WorkflowSubStep, error) {
	raw, ok := obj[api.FieldSteps]
	if !ok {
		return nil, nil
	}
	list, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("steps must be a list of steps")
	}
	return convertWorkflowSubSteps(list)
}

// optionalStringField reads an optional string field into dst.
func optionalStringField(m map[string]interface{}, key string, dst *string) error {
	raw, ok := m[key]
	if !ok {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		return fmt.Errorf("%s must be a string", key)
	}
	*dst = s
	return nil
}

// validateLongSteps checks the steps that make a run wait, loop, start a
// child or end (api.ValidateLongSteps), and every condition wherever it is.
func validateLongSteps(wf *api.Workflow) error {
	if err := api.ValidateLongSteps(wf, jq.Check); err != nil {
		return err
	}
	return api.VisitToolSteps(wf, func(s api.WorkflowToolStep) error {
		if err := validateWorkflowCondition(s.Condition); err != nil {
			return fmt.Errorf("step %s: %w", s.Path, err)
		}
		return nil
	})
}
