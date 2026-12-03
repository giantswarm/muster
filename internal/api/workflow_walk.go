package api

// WorkflowToolStep is a step that calls a tool, or starts a child run,
// wherever it is in a workflow; also a step of another kind that carries a
// condition or a dryRun answer.
type WorkflowToolStep struct {
	// Path names the step: its ID qualified by the IDs of the steps it is
	// in ("loop.inner"), "onFailure.", "onCancel." or "cancelWhen." for
	// those.
	Path        string
	Tool        string
	Args        map[string]interface{}
	Condition   *WorkflowCondition
	Description string
	// DryRun is the step's answer for a dry run that holds its write.
	DryRun interface{}
	// Child marks a workflow step: Tool is its child workflow's
	// workflow_<name> tool, which muster starts as a run of its own rather
	// than calls.
	Child bool
}

// VisitToolSteps calls visit for every step of wf that calls a tool or
// starts a child run, in definition order: each step with its forEach,
// parallel, wait and repeat sub-steps, then the cancelWhen, onFailure and
// onCancel steps. It stops at the first error visit returns.
func VisitToolSteps(wf *Workflow, visit func(WorkflowToolStep) error) error {
	if wf == nil {
		return nil
	}
	w := walker{visit: visit}
	for _, step := range wf.Steps {
		if err := w.step("", step); err != nil {
			return err
		}
	}
	if wf.CancelWhen != nil {
		if err := w.subs("cancelWhen.", wf.CancelWhen.Steps); err != nil {
			return err
		}
	}
	if err := w.subs("onFailure.", wf.OnFailure); err != nil {
		return err
	}
	return w.subs("onCancel.", wf.OnCancel)
}

// StepToolSteps is VisitToolSteps for one top-level step, collected.
func StepToolSteps(step WorkflowStep) []WorkflowToolStep {
	var steps []WorkflowToolStep
	_ = VisitToolSteps(&Workflow{Steps: []WorkflowStep{step}}, func(s WorkflowToolStep) error {
		steps = append(steps, s)
		return nil
	})
	return steps
}

type walker struct {
	visit func(WorkflowToolStep) error
}

// step visits a step of the workflow or of a repeat body.
func (w walker) step(prefix string, step WorkflowStep) error {
	path := prefix + step.ID
	switch {
	case step.Workflow != "":
		return w.visit(WorkflowToolStep{Path: path, Tool: "workflow_" + step.Workflow, Args: step.Args,
			Condition: step.Condition, Description: step.Description, DryRun: step.DryRun, Child: true})
	case step.Tool != "" || step.Condition != nil || step.DryRun != nil:
		if err := w.visit(WorkflowToolStep{Path: path, Tool: step.Tool, Args: step.Args,
			Condition: step.Condition, Description: step.Description, DryRun: step.DryRun}); err != nil {
			return err
		}
	}
	if step.ForEach != nil {
		if err := w.subs(path+".", step.ForEach.Steps); err != nil {
			return err
		}
	}
	if err := w.subs(path+".", step.Parallel); err != nil {
		return err
	}
	if step.Wait != nil {
		if err := w.subs(path+".", step.Wait.Steps); err != nil {
			return err
		}
	}
	if step.Repeat != nil {
		for _, body := range step.Repeat.Steps {
			if err := w.step(path+".", body); err != nil {
				return err
			}
		}
	}
	return nil
}

// subs visits sub-steps, a nested forEach's included.
func (w walker) subs(prefix string, subs []WorkflowSubStep) error {
	for _, sub := range subs {
		path := prefix + sub.ID
		if sub.Tool != "" || sub.Condition != nil || sub.DryRun != nil {
			if err := w.visit(WorkflowToolStep{Path: path, Tool: sub.Tool, Args: sub.Args,
				Condition: sub.Condition, Description: sub.Description, DryRun: sub.DryRun}); err != nil {
				return err
			}
		}
		if sub.ForEach != nil {
			if err := w.subs(path+".", sub.ForEach.Steps); err != nil {
				return err
			}
		}
	}
	return nil
}
