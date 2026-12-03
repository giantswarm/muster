package workflow

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// longRun is what the steps that may make a run wait -- wait, repeat and
// workflow -- need from the driver of their run.
type longRun interface {
	// now is the current time, as the run store keeps it.
	now() time.Time
	// refreshSignals reads the signals sent to the run since st last read
	// them.
	refreshSignals(ctx context.Context, st *runState) error
	// startChild starts the child run of a workflow step, or returns the
	// one it started: the child's ID derives from the step's call in ctx.
	startChild(ctx context.Context, st *runState, req childRequest) (*runstore.Run, error)
	// childRun returns a child run.
	childRun(ctx context.Context, id string) (*runstore.Run, error)
	// waitTimedOut counts a wait that reached its deadline.
	waitTimedOut(ctx context.Context)
}

// childRequest is the child run a workflow step starts.
type childRequest struct {
	step     string
	workflow string
	input    map[string]interface{}
	subject  string
}

// isLongStep reports whether a step is a wait, repeat, workflow or end step.
func isLongStep(step api.WorkflowStep) bool {
	return step.Wait != nil || step.Repeat != nil || step.Workflow != "" || step.End
}

// longRunOf is the driver behind hooks, nil outside a run.
func longRunOf(hooks runHooks) longRun {
	rt, _ := hooks.(longRun)
	return rt
}

// runLong runs a wait, repeat, workflow or end step from *progress: nil to
// begin it, else what it had done when it made the run wait. The step clears
// *progress once it is over.
func (we *WorkflowExecutor) runLong(ctx context.Context, rt longRun, wf string, step api.WorkflowStep, progress **stepProgress, execCtx *executionContext, st *runState) (stepOutcome, error) {
	if rt == nil {
		return stepOutcome{}, fmt.Errorf("step %s waits, repeats, starts a child workflow or ends the run, which only a workflow run does", step.ID)
	}
	if *progress == nil {
		if skip, outcome, err := we.evaluateCompositeCondition(ctx, wf, plainStepView(step), execCtx); err != nil || skip {
			return outcome, err
		}
	}
	switch {
	case step.End:
		execCtx.stepMetadata = append(execCtx.stepMetadata, stepMetadata{ID: step.ID, Status: statusCompleted})
		return stepOutcome{end: true}, nil
	case step.Wait != nil:
		return we.runWait(ctx, rt, wf, step, progress, execCtx, st)
	case step.Workflow != "":
		return we.runChild(ctx, rt, step, progress, execCtx, st)
	default:
		return we.runRepeat(ctx, rt, wf, step, progress, execCtx, st)
	}
}

// check runs read steps one after another in a scope of their own, their
// results landing in execCtx's, then renders until (false when empty). A
// read step that fails without allowFailure stops the check: stop is its
// outcome, whose failedRecord indexes the returned records.
func (we *WorkflowExecutor) check(ctx context.Context, wf string, steps []api.WorkflowSubStep, until string, execCtx *executionContext) (bool, []stepMetadata, *stepOutcome, error) {
	local := &executionContext{
		input:        execCtx.input,
		variables:    execCtx.variables,
		results:      execCtx.results,
		templateVars: []string{},
		stepMetadata: []stepMetadata{},
		outer:        execCtx,
		outerRecords: len(execCtx.stepMetadata),
	}
	for _, s := range steps {
		outcome, err := we.runStep(ctx, wf, subStepViewFrom(s), local)
		if err != nil {
			return false, local.stepMetadata, nil, err
		}
		if outcome.stop {
			return false, local.stepMetadata, &outcome, nil
		}
	}
	if until == "" {
		return false, local.stepMetadata, nil, nil
	}
	rendered, err := we.template.RenderGoTemplate(until, we.templateContext(local))
	if err != nil {
		return false, local.stepMetadata, nil, fmt.Errorf("until: %w", err)
	}
	return isConditionTrue(rendered), local.stepMetadata, nil, nil
}

// runWait runs a wait: it checks at once, then when it is woken and a check
// is due -- its interval passed, a signal arrived, its deadline came --
// until the check holds or the deadline passed. Between checks it makes the
// run wait. Only the records of the check that ended it are kept.
func (we *WorkflowExecutor) runWait(ctx context.Context, rt longRun, wf string, step api.WorkflowStep, progress **stepProgress, execCtx *executionContext, st *runState) (stepOutcome, error) {
	w := step.Wait
	if w.Event != nil {
		return we.runEventWait(ctx, rt, step, progress, execCtx, st)
	}
	now := rt.now()
	p := *progress
	if p == nil {
		timeout, err := time.ParseDuration(w.Timeout)
		if err != nil {
			return stepOutcome{}, fmt.Errorf("step %s: wait timeout: %w", step.ID, err)
		}
		deadline := now.Add(timeout)
		p = &stepProgress{Since: &now, Deadline: &deadline}
		*progress = p
	}
	if err := rt.refreshSignals(ctx, st); err != nil {
		return stepOutcome{}, err
	}
	timedOut := !now.Before(*p.Deadline)
	due := p.Checks == 0 || timedOut || st.SignalSeq > p.SignalSeq || (p.NextCheck != nil && !now.Before(*p.NextCheck))
	if !due {
		return stepOutcome{suspend: waitSuspension(step, p)}, nil
	}
	p.Checks++
	p.SignalSeq = st.SignalSeq
	holds, records, stop, err := we.check(withCallSuffix(ctx, "_"+strconv.Itoa(p.Checks)), wf, w.Steps, w.Until, execCtx)
	if err != nil {
		return stepOutcome{}, fmt.Errorf("step %s: %w", step.ID, err)
	}
	if stop != nil && stop.dry != nil {
		// A read step was a write the dry run held without an answer.
		*progress = nil
		execCtx.stepMetadata = append(execCtx.stepMetadata, records...)
		return *stop, nil
	}
	if w.Until == "" {
		holds = st.untakenSignal(w.Signal)
	}
	if stop == nil && !holds && !timedOut {
		p.NextCheck = nil
		if interval := api.CheckInterval(w.Every, len(w.Steps) > 0); interval > 0 {
			next := now.Add(interval)
			p.NextCheck = &next
		}
		return stepOutcome{suspend: waitSuspension(step, p)}, nil
	}

	*progress = nil
	offset := len(execCtx.stepMetadata)
	execCtx.stepMetadata = append(execCtx.stepMetadata, records...)
	execCtx.results[step.ID] = map[string]interface{}{
		"satisfied": holds && stop == nil,
		"timedOut":  stop == nil && !holds,
		"checks":    p.Checks,
		"since":     p.Since.Format(time.RFC3339Nano),
	}
	record := stepMetadata{ID: step.ID, Status: statusCompleted, AllowFailure: step.AllowFailure,
		Output: api.OutputEnabled(step.Output, step.Store), StartedAt: p.Since, EndedAt: &now}
	switch {
	case stop != nil:
		record.Status, record.Error = statusFailed, fmt.Sprintf("wait %s stopped: a read step failed", step.ID)
	case holds:
		if w.Signal != "" {
			st.takeSignal(w.Signal)
		}
		execCtx.stepMetadata = append(execCtx.stepMetadata, record)
		return stepOutcome{}, nil
	default:
		rt.waitTimedOut(ctx)
		record.Status, record.Error = statusFailed, fmt.Sprintf("wait %s timed out after %s (%d checks)", step.ID, w.Timeout, p.Checks)
	}
	execCtx.stepMetadata = append(execCtx.stepMetadata, record)
	switch {
	case step.AllowFailure:
		return stepOutcome{}, nil
	case stop != nil:
		if stop.fatalErr != nil {
			stop.failedRecord += offset
		}
		return *stop, nil
	default:
		return failedLongStep(step.ID, record.Error, len(execCtx.stepMetadata)-1), nil
	}
}

// waitSuspension is how a wait makes its run wait: until its next check or
// its deadline, whichever comes first.
func waitSuspension(step api.WorkflowStep, p *stepProgress) *suspension {
	wake := *p.Deadline
	if p.NextCheck != nil && p.NextCheck.Before(wake) {
		wake = *p.NextCheck
	}
	var what []string
	if step.Wait.Until != "" {
		what = append(what, "its until condition")
	}
	if step.Wait.Signal != "" {
		what = append(what, "signal "+step.Wait.Signal)
	}
	return &suspension{wakeAt: &wake, wait: api.WorkflowRunWait{
		Step: step.ID, For: strings.Join(what, " or "), Signal: step.Wait.Signal,
		NextCheck: p.NextCheck, Deadline: p.Deadline,
	}}
}

// failedLongStep is the outcome of a wait, repeat or workflow step that
// failed without allowFailure: the run fails as for a step error.
func failedLongStep(stepID, failure string, record int) stepOutcome {
	return stepOutcome{stop: true, fatalErr: errors.New(failure), failedStepID: stepID, errorMessage: failure, failedRecord: record}
}

// runChild runs a workflow step: it starts the child run, then makes the run
// wait until the child ended. Its result is {runId, status, output, error}.
func (we *WorkflowExecutor) runChild(ctx context.Context, rt longRun, step api.WorkflowStep, progress **stepProgress, execCtx *executionContext, st *runState) (stepOutcome, error) {
	record := stepMetadata{ID: step.ID, Tool: "workflow_" + step.Workflow, Status: statusCompleted,
		AllowFailure: step.AllowFailure, Output: api.OutputEnabled(step.Output, step.Store)}
	p := *progress
	if p == nil {
		input, err := we.resolveArguments(step.Args, execCtx)
		if err != nil {
			return stepOutcome{}, fmt.Errorf("failed to resolve arguments for step %s: %w", step.ID, err)
		}
		subject := ""
		if step.Subject != "" {
			rendered, err := we.template.RenderGoTemplate(step.Subject, we.templateContext(execCtx))
			if err != nil {
				return stepOutcome{}, fmt.Errorf("failed to render the subject of step %s: %w", step.ID, err)
			}
			subject = fmt.Sprint(rendered)
		}
		now := rt.now()
		record.Input, record.StartedAt = input, &now
		child, err := rt.startChild(ctx, st, childRequest{step: step.ID, workflow: step.Workflow, input: input, subject: subject})
		if err != nil {
			execCtx.results[step.ID] = map[string]interface{}{api.FieldError: err.Error()}
			return endLongStep(step, execCtx, record, err.Error()), nil
		}
		p = &stepProgress{Child: child.ID, Since: &now}
		*progress = p
	}
	child, err := rt.childRun(ctx, p.Child)
	if err != nil {
		return stepOutcome{}, fmt.Errorf("step %s: failed to read child run %s: %w", step.ID, p.Child, err)
	}
	if !child.Status.Ended() {
		return stepOutcome{suspend: &suspension{wait: api.WorkflowRunWait{
			Step: step.ID, For: "child run " + child.ID + " of workflow " + child.Workflow, ChildRunID: child.ID,
		}}}, nil
	}
	*progress = nil
	execCtx.results[step.ID] = map[string]interface{}{
		"runId": child.ID, api.FieldStatus: string(child.Status), "output": decoded(child.Result), api.FieldError: child.Error,
	}
	record.StartedAt, record.EndedAt = p.Since, child.EndedAt
	if at := stoppedAt(child); at != "" {
		// A dry child that stopped at a write stops its parent too.
		execCtx.stepMetadata = append(execCtx.stepMetadata, record)
		return stepOutcome{stop: true, dry: &dryStop{step: step.ID,
			reason: fmt.Sprintf("its child run %s of workflow %s stopped at %s", child.ID, child.Workflow, at)}}, nil
	}
	failure := ""
	if child.Status != runstore.StatusCompleted {
		failure = fmt.Sprintf("child run %s of workflow %s %s", child.ID, child.Workflow, child.Status)
		if child.Error != "" {
			failure += ": " + child.Error
		}
	}
	return endLongStep(step, execCtx, record, failure), nil
}

// endLongStep records a wait, repeat or workflow step that is over, failed
// when failure is set: allowFailure lets the run go on.
func endLongStep(step api.WorkflowStep, execCtx *executionContext, record stepMetadata, failure string) stepOutcome {
	if failure != "" {
		record.Status, record.Error = statusFailed, failure
	}
	execCtx.stepMetadata = append(execCtx.stepMetadata, record)
	if failure == "" || step.AllowFailure {
		return stepOutcome{}
	}
	return failedLongStep(step.ID, failure, len(execCtx.stepMetadata)-1)
}
