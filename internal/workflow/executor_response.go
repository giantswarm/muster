package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
)

// buildStepsArray creates a consolidated steps array from step metadata and
// results. When includeAllResults is true (debug/verbose mode), every recorded
// step result is surfaced regardless of its output flag; otherwise only
// output-flagged steps surface their result in the returned document. The
// record at index failedRecord (-1 for none) carries errorMessage.
func (we *WorkflowExecutor) buildStepsArray(stepMetadata []stepMetadata, results map[string]interface{}, failedRecord int, errorMessage string, includeAllResults bool) []map[string]interface{} {
	var steps []map[string]interface{}

	for i, stepMeta := range stepMetadata {
		step := map[string]interface{}{
			"id":            stepMeta.ID,
			"tool":          stepMeta.Tool,
			api.FieldStatus: stepMeta.Status,
		}

		// Add condition information if present
		if stepMeta.ConditionEvaluation != nil {
			step["condition_evaluation"] = *stepMeta.ConditionEvaluation
		}
		if stepMeta.ConditionResult != nil {
			step["condition_result"] = stepMeta.ConditionResult
		}
		if stepMeta.ConditionTool != "" {
			step["condition_tool"] = stepMeta.ConditionTool
		}

		// Add allow_failure flag if true
		if stepMeta.AllowFailure {
			step["allow_failure"] = stepMeta.AllowFailure
		}

		// Add result for output steps (the returned document). Results are
		// always recorded for referencing, but only surfaced here when
		// requested -- or for every step in debug mode (includeAllResults).
		resultKey := stepMeta.ID
		if stepMeta.ResultKey != "" {
			resultKey = stepMeta.ResultKey
		}
		if stepMeta.Iteration != nil {
			step["iteration"] = *stepMeta.Iteration
		}
		if stepMeta.OuterIteration != nil {
			step["outer_iteration"] = *stepMeta.OuterIteration
		}
		if (stepMeta.Output || includeAllResults) && results[resultKey] != nil {
			step["result"] = results[resultKey]
		}

		if i == failedRecord {
			step["error"] = errorMessage
		}

		steps = append(steps, step)
	}

	return steps
}

// buildResponse assembles the default workflow response (run_id,
// workflow, status, input, steps[], template_vars). includeAllResults surfaces
// every recorded step result (debug/verbose); otherwise only output-flagged
// steps surface theirs. extra carries additional top-level fields, e.g. the
// rendered output template ("output") or an output template error ("output_error").
func (we *WorkflowExecutor) buildResponse(workflow *api.Workflow, execCtx *executionContext, status string, includeAllResults bool, extra map[string]interface{}) map[string]interface{} {
	steps := we.buildStepsArray(execCtx.stepMetadata, execCtx.results, -1, "", includeAllResults)
	resp := map[string]interface{}{
		api.FieldRunID:  "", // the run's ID, set by the adapter
		fieldWorkflow:   workflow.Name,
		api.FieldStatus: status,
		api.FieldInput:  execCtx.input,
		api.FieldSteps:  steps,
		"template_vars": execCtx.templateVars,
	}
	for k, v := range extra {
		resp[k] = v
	}
	return resp
}

// marshalResponse serialises an response to a single-text-content MCP result.
// On a marshal failure it falls back to a minimal error payload so the caller
// always receives a usable result. isError sets the result's IsError flag.
func marshalResponse(resp map[string]interface{}, isError bool) *mcp.CallToolResult {
	respJSON, err := json.Marshal(resp)
	if err != nil {
		respJSON = []byte(fmt.Sprintf(`{"error": "failed to marshal workflow response: %s"}`, err.Error()))
		isError = true
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{mcp.NewTextContent(string(respJSON))},
		IsError: isError,
	}
}

// runOnFailure runs the workflow's onFailure handlers best-effort: each is
// forced to allow failure so cleanup proceeds even if individual steps error.
func (we *WorkflowExecutor) runOnFailure(ctx context.Context, workflow *api.Workflow, execCtx *executionContext) {
	we.runCleanup(ctx, workflow.Name, "onFailure", workflow.OnFailure, execCtx)
}

// runCleanup runs cleanup steps (onFailure, onCancel) best-effort, each
// forced to allow failure, their calls named "<kind>.<step>".
func (we *WorkflowExecutor) runCleanup(ctx context.Context, workflowName, kind string, steps []api.WorkflowSubStep, execCtx *executionContext) {
	if len(steps) == 0 {
		return
	}
	if errors.Is(context.Cause(ctx), errLeaseGone) {
		// The replica that resumes the run runs them.
		logging.Debug("WorkflowExecutor", "Not running the %s steps of workflow %s here: %v", kind, workflowName, context.Cause(ctx))
		return
	}
	logging.Debug("WorkflowExecutor", "Running %d %s step(s) for workflow %s", len(steps), kind, workflowName)
	ctx = withCallPrefix(ctx, kind+".")
	for _, ss := range steps {
		view := subStepViewFrom(ss)
		view.AllowFailure = true
		if _, err := we.runStep(ctx, workflowName, view, execCtx); err != nil {
			logging.Error("WorkflowExecutor", err, "%s step %s errored", kind, ss.ID)
		}
	}
}

// failWorkflow runs onFailure cleanup and produces the failure result. A Go
// error from a step yields a partial-result payload plus the wrapped error; a
// step that returned an error *result* surfaces that result directly.
func (we *WorkflowExecutor) failWorkflow(ctx context.Context, workflow *api.Workflow, execCtx *executionContext, outcome stepOutcome) (*mcp.CallToolResult, error) {
	we.runOnFailure(ctx, workflow, execCtx)

	if outcome.fatalErr == nil {
		return outcome.result, nil
	}

	steps := we.buildStepsArray(execCtx.stepMetadata, execCtx.results, outcome.failedRecord, outcome.errorMessage, false)
	partialResult := map[string]interface{}{
		api.FieldRunID:  "",
		fieldWorkflow:   workflow.Name,
		api.FieldStatus: statusFailed,
		api.FieldInput:  execCtx.input,
		api.FieldSteps:  steps,
		"template_vars": execCtx.templateVars,
	}
	partialJSON, jsonErr := json.Marshal(partialResult)
	if jsonErr != nil {
		return nil, fmt.Errorf("step %s failed: %w", outcome.failedStepID, outcome.fatalErr)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{mcp.NewTextContent(string(partialJSON))},
		IsError: true,
	}, fmt.Errorf("step %s failed: %w", outcome.failedStepID, outcome.fatalErr)
}

// finish builds the response of a run whose steps all ran: the rendered
// output template when the workflow declares one, else the default response.
func (we *WorkflowExecutor) finish(workflow *api.Workflow, execCtx *executionContext, st *runState) runEnd {
	// When the workflow declares an output template, render it once against the
	// completed step results and return it in place of the default response. This
	// lets a workflow return a small, shaped document instead of dumping every
	// step result. Referencing here works for every step regardless of its output
	// flag (see #873).
	if len(workflow.Output) > 0 {
		rendered, err := we.renderOutputTemplate(workflow.Output, execCtx)
		if err != nil {
			// An output template render error must not discard the step results that
			// already succeeded. Return the full debug response (every recorded
			// result) alongside the error so the underlying data stays
			// recoverable for debugging the output template (#877).
			logging.Error("WorkflowExecutor", err, "Failed to render output template")
			wrapped := fmt.Errorf("failed to render output template: %w", err)
			resp := we.buildResponse(workflow, execCtx, statusCompleted, true, map[string]interface{}{
				"output_error": wrapped.Error(),
			})
			return runEnd{result: marshalResponse(resp, true), err: wrapped, failed: true, failure: wrapped.Error()}
		}
		// Debug mode keeps the full response (run_id, status, steps[] with
		// every recorded result) and surfaces the rendered output template under
		// "output" (#877). Default mode returns only the output template.
		if st.Debug {
			resp := we.buildResponse(workflow, execCtx, statusCompleted, true, map[string]interface{}{
				fieldOutput: rendered,
			})
			return runEnd{result: marshalResponse(resp, false)}
		}
		outputJSON, err := json.Marshal(rendered)
		if err != nil {
			err = fmt.Errorf("failed to marshal rendered output: %w", err)
			return runEnd{err: err, failed: true, failure: err.Error()}
		}
		logging.Debug("WorkflowExecutor", "Rendered output template for workflow %s: %s (%d bytes)", workflow.Name, logging.Shape(rendered), len(outputJSON))
		return runEnd{result: &mcp.CallToolResult{
			Content: []mcp.Content{mcp.NewTextContent(string(outputJSON))},
		}}
	}

	// Build clean final result with consolidated step information. Debug mode
	// surfaces every recorded step result, not just the output-flagged ones.
	steps := we.buildStepsArray(execCtx.stepMetadata, execCtx.results, -1, "", st.Debug)

	finalResult := map[string]interface{}{
		api.FieldRunID:  "", // the run's ID, set by the adapter
		fieldWorkflow:   workflow.Name,
		api.FieldStatus: statusCompleted,
		api.FieldInput:  execCtx.input,
		api.FieldSteps:  steps,
		"template_vars": execCtx.templateVars,
	}

	// If the last step isn't an output step, merge its result into the top level.
	// Only applies to plain tool steps; forEach/parallel steps produce no single
	// result to merge. The result merged is the last one a step produced: a
	// successful step's stored result -- what its paginate and jq options made
	// of the tool's result -- or an error result's own content.
	if st.LastStepID != "" && len(workflow.Steps) > 0 {
		lastStep := workflow.Steps[len(workflow.Steps)-1]
		if !api.OutputEnabled(lastStep.Output, lastStep.Store) && lastStep.Tool != "" {
			logging.Debug("WorkflowExecutor", "Last step %s is not an output step, merging result into top level", lastStep.ID)
			lastResultData := execCtx.results[st.LastStepID]
			if st.LastIsError {
				lastResultData = st.LastErrorData
			}
			if lastResultMap, ok := lastResultData.(map[string]interface{}); ok {
				for k, v := range lastResultMap {
					finalResult[k] = v
				}
				logging.Debug("WorkflowExecutor", "Merged last step %s result into final result: keys=%s", lastStep.ID, logging.KeyNames(lastResultMap))
			}
		}
	}

	// The final result carries the workflow input and every step result --
	// user data -- so the log names its keys and reports its size only.
	logging.Debug("WorkflowExecutor", "Final result for workflow %s: keys=%s", workflow.Name, logging.KeyNames(finalResult))

	resultJSON, err := json.Marshal(finalResult)
	if err != nil {
		logging.Error("WorkflowExecutor", err, "Failed to marshal final result")
		err = fmt.Errorf("failed to marshal result: %w", err)
		return runEnd{err: err, failed: true, failure: err.Error()}
	}
	logging.Debug("WorkflowExecutor", "Final result JSON for workflow %s: %d bytes", workflow.Name, len(resultJSON))

	return runEnd{result: &mcp.CallToolResult{
		Content: []mcp.Content{
			mcp.NewTextContent(string(resultJSON)),
		},
	}}
}

// firstText is the text of a tool result's first content, "" without one.
func firstText(result *mcp.CallToolResult) string {
	if result == nil || len(result.Content) == 0 {
		return ""
	}
	if text, ok := result.Content[0].(mcp.TextContent); ok {
		return text.Text
	}
	return ""
}
