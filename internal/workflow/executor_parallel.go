package workflow

import (
	"context"
	"fmt"
	"sync"

	"github.com/giantswarm/muster/v5/internal/api"
)

// runParallel executes a parallel step: its sub-steps run concurrently against
// isolated contexts (shared read-only input/vars, a snapshot of results), and
// their effects are merged back deterministically after the group joins. This
// keeps concurrent execution race-free; siblings cannot observe one another's
// results.
func (we *WorkflowExecutor) runParallel(ctx context.Context, workflowName string, step api.WorkflowStep, execCtx *executionContext) (stepOutcome, error) {
	if skip, outcome, err := we.evaluateCompositeCondition(ctx, workflowName, plainStepView(step), execCtx); err != nil || skip {
		return outcome, err
	}

	type subResult struct {
		local   *executionContext
		outcome stepOutcome
		err     error
	}
	results := make([]subResult, len(step.Parallel))

	var wg sync.WaitGroup
	for i, ss := range step.Parallel {
		wg.Add(1)
		go func(i int, ss api.WorkflowSubStep) {
			defer wg.Done()
			local := &executionContext{
				input:        execCtx.input,
				variables:    execCtx.variables,
				results:      copyResults(execCtx.results),
				templateVars: make([]string, 0),
				stepMetadata: make([]stepMetadata, 0),
				outer:        execCtx,
				outerRecords: len(execCtx.stepMetadata),
			}
			outcome, err := we.runStep(ctx, workflowName, subStepViewFrom(ss), local)
			results[i] = subResult{local: local, outcome: outcome, err: err}
		}(i, ss)
	}
	wg.Wait()

	// fatal is the failure that stops the group, held the first write a dry
	// run held without an answer, which stops it whatever allowFailure
	// says.
	var fatal, held *stepOutcome
	for i, ss := range step.Parallel {
		r := results[i]
		if r.err != nil {
			return stepOutcome{}, r.err
		}
		if v, ok := r.local.results[ss.ID]; ok {
			execCtx.results[ss.ID] = v
		}
		offset := len(execCtx.stepMetadata)
		execCtx.stepMetadata = append(execCtx.stepMetadata, r.local.stepMetadata...)
		execCtx.templateVars = append(execCtx.templateVars, r.local.templateVars...)
		// A Go error takes precedence over an IsError result: only it yields
		// the failure document, so the outcome does not depend on the order
		// of the sub-steps.
		switch {
		case r.outcome.dry != nil:
			if held == nil {
				oc := r.outcome
				held = &oc
			}
		case r.outcome.stop && (fatal == nil || (fatal.fatalErr == nil && r.outcome.fatalErr != nil)):
			oc := r.outcome
			oc.failedRecord += offset
			fatal = &oc
		}
	}

	switch {
	case fatal != nil && !step.AllowFailure:
		return *fatal, nil
	case held != nil:
		return *held, nil
	}
	return stepOutcome{}, nil
}

// resolveForEachItems resolves a forEach items expression to a list. The
// expression must be a reference that yields an array (e.g. "{{ .input.items }}").
func (we *WorkflowExecutor) resolveForEachItems(itemsExpr string, execCtx *executionContext) ([]interface{}, error) {
	resolved, err := we.resolveValue(itemsExpr, execCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve items expression: %w", err)
	}
	switch v := resolved.(type) {
	case []interface{}:
		return v, nil
	case nil:
		return nil, fmt.Errorf("items expression %q resolved to nil", itemsExpr)
	default:
		return nil, fmt.Errorf("items expression %q resolved to %T, expected a list", itemsExpr, resolved)
	}
}
