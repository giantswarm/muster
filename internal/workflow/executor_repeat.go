package workflow

import (
	"context"
	"fmt"
	"strconv"

	"github.com/giantswarm/muster/v5/internal/api"
)

// runRepeat runs a repeat: its body, then its until, round after round until
// until holds or max rounds ran. .repeat.round is the round, from 1. Each
// round starts with the body's results cleared, and its tool calls are
// named "<step>_<round>". A wait or workflow step in the body that makes the
// run wait suspends the repeat where it is. Its result is {rounds,
// satisfied}.
func (we *WorkflowExecutor) runRepeat(ctx context.Context, rt longRun, wf string, step api.WorkflowStep, progress **stepProgress, execCtx *executionContext, st *runState) (stepOutcome, error) {
	r := step.Repeat
	p := *progress
	if p == nil {
		p = &stepProgress{Round: 1}
		*progress = p
		clearResults(r.Steps, execCtx)
	}
	defer func() { execCtx.repeat = nil }()
	for {
		execCtx.repeat = map[string]interface{}{"round": p.Round}
		roundCtx := withCallSuffix(ctx, "_"+strconv.Itoa(p.Round))
		for p.Body < len(r.Steps) {
			body := r.Steps[p.Body]
			first := len(execCtx.stepMetadata)
			var outcome stepOutcome
			var err error
			if isLongStep(body) {
				outcome, err = we.runLong(roundCtx, rt, wf, body, &p.Inner, execCtx, st)
			} else {
				outcome, err = we.runStep(roundCtx, wf, plainStepView(body), execCtx)
			}
			keepResults(execCtx, first)
			switch {
			case err != nil:
				return outcome, err
			case outcome.suspend != nil:
				return stepOutcome{suspend: outcome.suspend.inStep(step.ID)}, nil
			case outcome.end:
				*progress = nil
				return outcome, nil
			case outcome.stop:
				*progress = nil
				if !step.AllowFailure || outcome.dry != nil {
					return outcome, nil
				}
				return we.endRepeat(step, p.Round, false, execCtx, fmt.Sprintf("repeat %s stopped in round %d: step %s failed", step.ID, p.Round, body.ID)), nil
			}
			p.Body++
			p.Inner = nil
		}
		rendered, err := we.template.RenderGoTemplate(r.Until, we.templateContext(execCtx))
		if err != nil {
			return stepOutcome{}, fmt.Errorf("step %s: until: %w", step.ID, err)
		}
		if isConditionTrue(rendered) {
			*progress = nil
			return we.endRepeat(step, p.Round, true, execCtx, ""), nil
		}
		if p.Round >= r.Max {
			*progress = nil
			return we.endRepeat(step, p.Round, false, execCtx, fmt.Sprintf("repeat %s: until did not hold after %d rounds", step.ID, p.Round)), nil
		}
		p.Round++
		p.Body = 0
		clearResults(r.Steps, execCtx)
	}
}

// endRepeat records a repeat that is over.
func (we *WorkflowExecutor) endRepeat(step api.WorkflowStep, rounds int, satisfied bool, execCtx *executionContext, failure string) stepOutcome {
	execCtx.results[step.ID] = map[string]interface{}{"rounds": rounds, "satisfied": satisfied}
	record := stepMetadata{ID: step.ID, Status: statusCompleted, AllowFailure: step.AllowFailure, Output: api.OutputEnabled(step.Output, step.Store)}
	return endLongStep(step, execCtx, record, failure)
}

// clearResults removes the results of a repeat body's steps.
func clearResults(body []api.WorkflowStep, execCtx *executionContext) {
	for _, s := range body {
		delete(execCtx.results, s.ID)
	}
}

// keepResults keeps on each record from first on the result it has now: a
// later round reuses the result key.
func keepResults(execCtx *executionContext, first int) {
	for i := first; i < len(execCtx.stepMetadata); i++ {
		record := &execCtx.stepMetadata[i]
		if record.Status == statusSkipped {
			continue
		}
		key := record.ResultKey
		if key == "" {
			key = record.ID
		}
		record.result = execCtx.results[key]
	}
}
