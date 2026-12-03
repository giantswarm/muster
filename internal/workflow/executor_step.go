package workflow

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
)

// subStepView is the common shape of an executable tool step, shared by
// top-level plain steps, forEach/parallel sub-steps, and onFailure handlers.
type subStepView struct {
	ID           string
	Tool         string
	Args         map[string]interface{}
	Condition    *api.WorkflowCondition
	Output       bool
	AllowFailure bool
	Paginate     *api.WorkflowPaginate
	JQ           string
	// DryRun is the answer a dry run takes for the step's held write.
	DryRun interface{}
}

func plainStepView(step api.WorkflowStep) subStepView {
	return subStepView{
		ID:           step.ID,
		Tool:         step.Tool,
		Args:         step.Args,
		Condition:    step.Condition,
		Output:       api.OutputEnabled(step.Output, step.Store),
		AllowFailure: step.AllowFailure,
		Paginate:     step.Paginate,
		JQ:           step.JQ,
		DryRun:       step.DryRun,
	}
}

func subStepViewFrom(ss api.WorkflowSubStep) subStepView {
	return subStepView{
		ID:           ss.ID,
		Tool:         ss.Tool,
		Args:         ss.Args,
		Condition:    ss.Condition,
		Output:       api.OutputEnabled(ss.Output, ss.Store),
		AllowFailure: ss.AllowFailure,
		Paginate:     ss.Paginate,
		JQ:           ss.JQ,
		DryRun:       ss.DryRun,
	}
}

// stepOutcome reports how a step (or composite step) affected the workflow.
type stepOutcome struct {
	// stop indicates the workflow must stop because a non-allowFailure step failed.
	stop bool
	// result is the surfaced result: for a plain successful step the tool result;
	// for a fatal IsError stop the offending error result; nil otherwise.
	result *mcp.CallToolResult
	// fatalErr is the Go error that caused a fatal stop (nil for an IsError stop).
	fatalErr error
	// failedStepID / errorMessage describe the failing step for partial-result reporting.
	failedStepID string
	errorMessage string
	// failedRecord is the index of the failing step's record in the
	// stepMetadata of the context the outcome is returned in. The ID alone is
	// ambiguous: a forEach body step has one record per iteration, and an
	// onFailure step may reuse a step's ID.
	failedRecord int
	// suspend is set when the step made the run wait.
	suspend *suspension
	// end is set when an end step ended the run.
	end bool
	// dry is set, with stop, when a dry run stopped at a write it held
	// without an answer: the run completes there; no allowFailure lets it
	// go on.
	dry *dryStop
}

// templateContext builds the variable context exposed to templates: workflow
// input, user/loop variables, and previous step results.
func (we *WorkflowExecutor) templateContext(execCtx *executionContext) map[string]interface{} {
	tctx := map[string]interface{}{
		api.FieldInput: execCtx.input,
		"vars":         execCtx.variables,
		"results":      execCtx.results,
		"context":      execCtx.results, // Alias for results to support .context.variable syntax
		"signals":      map[string]interface{}{},
	}
	for c := execCtx; c != nil; c = c.outer {
		if c.signals != nil {
			tctx["signals"] = c.signals
			break
		}
	}
	for c := execCtx; c != nil; c = c.outer {
		if c.repeat != nil {
			tctx["repeat"] = c.repeat
			break
		}
	}
	for c := execCtx; c != nil; c = c.outer {
		if c.event != nil {
			tctx["event"] = c.event
			break
		}
	}
	return tctx
}

// isConditionTrue interprets a rendered template-condition result as a boolean.
func isConditionTrue(rendered interface{}) bool {
	switch v := rendered.(type) {
	case bool:
		return v
	case string:
		return v == "true"
	default:
		return false
	}
}

// runStep executes a single tool step: condition gate, argument resolution,
// tool call, result storage, and metadata recording. It honors the step's own
// AllowFailure and reports via stepOutcome whether the workflow must stop.
func (we *WorkflowExecutor) runStep(ctx context.Context, workflowName string, s subStepView, execCtx *executionContext) (stepOutcome, error) {
	var conditionEvaluation *bool
	var conditionResult interface{}
	var conditionTool string

	if s.Condition != nil {
		passed, eval, condResult, condTool, err := we.evaluateStepCondition(ctx, workflowName, s, execCtx)
		if err != nil {
			if stop, held := we.stopAtHeldCondition(err, s, execCtx); held {
				return stop, nil
			}
			return stepOutcome{}, err
		}
		conditionEvaluation, conditionResult, conditionTool = eval, condResult, condTool

		we.eventCallback.GenerateStepEvent(workflowName, s.ID, "condition_evaluated", map[string]interface{}{
			"tool":             s.Tool,
			"condition_result": fmt.Sprintf("%t", passed),
		})

		if !passed {
			logging.Debug("WorkflowExecutor", "Step %s condition failed, skipping step", s.ID)
			we.eventCallback.GenerateStepEvent(workflowName, s.ID, "step_skipped", map[string]interface{}{
				"tool":             s.Tool,
				"condition_result": "false",
			})
			execCtx.stepMetadata = append(execCtx.stepMetadata, stepMetadata{
				ID:                  s.ID,
				Tool:                s.Tool,
				Output:              s.Output,
				Status:              statusSkipped,
				AllowFailure:        s.AllowFailure,
				ConditionEvaluation: conditionEvaluation,
				ConditionResult:     conditionResult,
				ConditionTool:       conditionTool,
			})
			return stepOutcome{}, nil
		}
	}

	resolvedArgs, err := we.resolveArguments(s.Args, execCtx)
	if err != nil {
		return stepOutcome{}, fmt.Errorf("failed to resolve arguments for step %s: %w", s.ID, err)
	}
	logging.Debug("WorkflowExecutor", "Step %s resolved args: %s", s.ID, logging.KeyNames(resolvedArgs))

	if held := we.heldWrite(ctx, s.ID, s.Tool); held != nil {
		return we.holdStep(s, resolvedArgs, held, stepMetadata{ID: s.ID, Tool: s.Tool, Output: s.Output, AllowFailure: s.AllowFailure,
			ConditionEvaluation: conditionEvaluation, ConditionResult: conditionResult, ConditionTool: conditionTool}, execCtx)
	}

	we.eventCallback.GenerateStepEvent(workflowName, s.ID, "step_started", map[string]interface{}{"tool": s.Tool})

	started := we.now()
	stepCtx, endStepSpan := startStepSpan(ctx, workflowName, s.ID, s.Tool)
	result, resultData, err := we.callTool(stepCtx, s, resolvedArgs)
	// The jq program reshapes a successful result before it is stored; one
	// that fails fails the step like a failed call.
	if err == nil && !result.IsError && s.JQ != "" {
		resultData, err = we.project(stepCtx, s.JQ, resultData, execCtx)
	}
	endStepSpan(result != nil && result.IsError, err)
	ended := we.now()

	if err != nil {
		logging.Error("WorkflowExecutor", err, "Step %s failed", s.ID)
		we.eventCallback.GenerateStepEvent(workflowName, s.ID, "step_failed", map[string]interface{}{
			"tool":          s.Tool,
			api.FieldError:  err.Error(),
			"allow_failure": s.AllowFailure,
		})
		execCtx.stepMetadata = append(execCtx.stepMetadata, stepMetadata{
			ID:                  s.ID,
			Tool:                s.Tool,
			Output:              s.Output,
			Status:              statusFailed,
			AllowFailure:        s.AllowFailure,
			ConditionEvaluation: conditionEvaluation,
			ConditionResult:     conditionResult,
			ConditionTool:       conditionTool,
			Input:               resolvedArgs,
			StartedAt:           &started,
			EndedAt:             &ended,
			Error:               err.Error(),
		})
		// Always record a result for the failed step so later steps and the
		// output template can reference it, regardless of the output flag.
		execCtx.results[s.ID] = map[string]interface{}{
			api.FieldError:   err.Error(),
			api.FieldSuccess: false,
			"isError":        true,
		}
		if s.AllowFailure {
			logging.Debug("WorkflowExecutor", "Step %s failed but allow_failure is true, continuing", s.ID)
			return stepOutcome{}, nil
		}
		return stepOutcome{stop: true, fatalErr: err, failedStepID: s.ID, errorMessage: err.Error(), failedRecord: len(execCtx.stepMetadata) - 1}, nil
	}

	// Always record the step result so later steps and the output template can
	// reference it via {{ .results.<id>.<field> }}, regardless of the output
	// flag. The output flag only controls visibility in the returned document.
	execCtx.results[s.ID] = resultData
	logging.Debug("WorkflowExecutor", "Recorded result from step %s: %s", s.ID, logging.Shape(resultData))

	we.eventCallback.GenerateStepEvent(workflowName, s.ID, "step_completed", map[string]interface{}{"tool": s.Tool})

	execCtx.stepMetadata = append(execCtx.stepMetadata, stepMetadata{
		ID:                  s.ID,
		Tool:                s.Tool,
		Output:              s.Output,
		Status:              statusCompleted,
		AllowFailure:        s.AllowFailure,
		ConditionEvaluation: conditionEvaluation,
		ConditionResult:     conditionResult,
		ConditionTool:       conditionTool,
		Input:               resolvedArgs,
		StartedAt:           &started,
		EndedAt:             &ended,
	})

	if result.IsError {
		logging.Error("WorkflowExecutor", fmt.Errorf("step returned error"), "Step %s returned error result", s.ID)
		we.eventCallback.GenerateStepEvent(workflowName, s.ID, "step_failed", map[string]interface{}{
			"tool":          s.Tool,
			api.FieldError:  "step returned error result",
			"allow_failure": s.AllowFailure,
		})
		errorMessage := firstText(result)
		record := &execCtx.stepMetadata[len(execCtx.stepMetadata)-1]
		record.Status, record.Error = statusFailed, errorMessage
		if record.Error == "" {
			record.Error = "the tool returned an error result"
		}
		if s.AllowFailure {
			execCtx.results[s.ID] = map[string]interface{}{
				api.FieldSuccess: false,
				"isError":        true,
				api.FieldError:   errorMessage,
			}
			return stepOutcome{result: result}, nil
		}
		return stepOutcome{stop: true, result: result}, nil
	}

	return stepOutcome{result: result}, nil
}

// project runs a step's jq program on its result, with the workflow input and
// loop variables in scope.
func (we *WorkflowExecutor) project(ctx context.Context, program string, data interface{}, execCtx *executionContext) (interface{}, error) {
	p, err := we.jq.Get(program)
	if err != nil {
		return nil, fmt.Errorf("jq: %w", err)
	}
	projected, err := p.Run(ctx, data, execCtx.input, execCtx.variables)
	if err != nil {
		return nil, fmt.Errorf("jq: %w", err)
	}
	return projected, nil
}

// copyResults returns a shallow copy of a results map for isolated concurrent reads.
func copyResults(m map[string]interface{}) map[string]interface{} {
	c := make(map[string]interface{}, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}
