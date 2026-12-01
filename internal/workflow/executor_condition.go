package workflow

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
)

// evaluateStepCondition resolves a step's condition and reports whether the
// step should run. It supports three forms: a boolean Go-template gate
// (Template), a reference to a previous step's result (FromStep), and an
// inline condition tool call, each validated against Expect/ExpectNot.
func (we *WorkflowExecutor) evaluateStepCondition(ctx context.Context, workflowName string, s subStepView, execCtx *executionContext) (bool, *bool, interface{}, string, error) {
	cond := s.Condition
	logging.Debug("WorkflowExecutor", "Step %s has condition, evaluating...", s.ID)

	// Boolean Go-template gate.
	if cond.Template != "" {
		rendered, err := we.template.RenderGoTemplate(cond.Template, we.templateContext(execCtx))
		if err != nil {
			return false, nil, nil, "template", fmt.Errorf("failed to evaluate condition template for step %s: %w", s.ID, err)
		}
		passed := isConditionTrue(rendered)
		logging.Debug("WorkflowExecutor", "Step %s template condition %q -> %v", s.ID, cond.Template, passed)
		return passed, &passed, rendered, "template", nil
	}

	var conditionToolResult *mcp.CallToolResult
	var conditionError error
	var conditionResult interface{}
	var conditionTool string

	if cond.FromStep != "" {
		logging.Debug("WorkflowExecutor", "Step %s condition references previous step: %s", s.ID, cond.FromStep)

		var referencedStepResult interface{}
		found := false

		// Only the latest record counts: inside forEach, an earlier iteration's
		// record says nothing about this one.
		if stepMeta, ok := execCtx.latestRecord(cond.FromStep); ok {
			switch {
			case execCtx.results[stepMeta.ID] != nil:
				referencedStepResult = execCtx.results[stepMeta.ID]
				found = true
			case stepMeta.Status == statusFailed:
				referencedStepResult = map[string]interface{}{
					api.FieldError:   fmt.Sprintf("Step %s failed", stepMeta.ID),
					api.FieldSuccess: false,
					"isError":        true,
					api.FieldStatus:  stepMeta.Status,
				}
				found = true
			case stepMeta.Status == statusCompleted:
				referencedStepResult = map[string]interface{}{
					api.FieldSuccess: true,
					api.FieldStatus:  stepMeta.Status,
				}
				found = true
			}
		}

		if !found {
			logging.Error("WorkflowExecutor", fmt.Errorf("referenced step not found"), "Step %s condition references non-existent step result: %s", s.ID, cond.FromStep)
			return false, nil, nil, "", fmt.Errorf("step %s condition references non-existent step result: %s", s.ID, cond.FromStep)
		}

		resultJSON, err := json.Marshal(referencedStepResult)
		if err != nil {
			return false, nil, nil, "", fmt.Errorf("failed to marshal referenced step result for condition evaluation: %w", err)
		}

		conditionToolResult = &mcp.CallToolResult{
			Content: []mcp.Content{mcp.NewTextContent(string(resultJSON))},
			IsError: false,
		}

		if resultMap, ok := referencedStepResult.(map[string]interface{}); ok {
			if isError, exists := resultMap["isError"].(bool); exists && isError {
				conditionToolResult.IsError = true
			}
		}

		conditionTool = fmt.Sprintf("from_step:%s", cond.FromStep)
		conditionResult = referencedStepResult
	} else {
		conditionTool = cond.Tool

		resolvedConditionArgs, err := we.resolveArguments(cond.Args, execCtx)
		if err != nil {
			return false, nil, nil, "", fmt.Errorf("failed to resolve condition arguments for step %s: %w", s.ID, err)
		}

		if held := we.heldWrite(ctx, s.ID+".condition", cond.Tool); held != nil {
			return false, nil, nil, cond.Tool, &heldCondition{tool: cond.Tool, args: resolvedConditionArgs, held: held}
		}
		condCtx, endCondSpan := startStepSpan(ctx, workflowName, s.ID+".condition", cond.Tool)
		conditionToolResult, conditionError = we.toolCaller.CallToolInternal(keyed(condCtx, s.ID+".condition"), cond.Tool, resolvedConditionArgs)
		endCondSpan(conditionToolResult != nil && conditionToolResult.IsError, conditionError)
		if conditionError != nil {
			logging.Debug("WorkflowExecutor", "Step %s condition tool failed: %v", s.ID, conditionError)
			conditionResult = false
		} else if len(conditionToolResult.Content) > 0 {
			if textContent, ok := conditionToolResult.Content[0].(mcp.TextContent); ok {
				var parsedResult interface{}
				if err := json.Unmarshal([]byte(textContent.Text), &parsedResult); err != nil {
					conditionResult = textContent.Text
				} else {
					conditionResult = parsedResult
				}
			}
		}
	}

	conditionPassed := true

	if conditionError != nil {
		conditionPassed = false
	} else {
		hasExpect := len(cond.Expect.JsonPath) > 0
		hasExpectNot := len(cond.ExpectNot.JsonPath) > 0
		if !hasExpect && !hasExpectNot {
			hasExpect = true
		}

		if hasExpect {
			expectPassed := (!conditionToolResult.IsError) == cond.Expect.Success
			if expectPassed && len(cond.Expect.JsonPath) > 0 {
				jsonPathPassed, err := we.validateJsonPath(conditionToolResult, cond.Expect.JsonPath, execCtx)
				if err != nil {
					expectPassed = false
				} else {
					expectPassed = jsonPathPassed
				}
			}
			conditionPassed = conditionPassed && expectPassed
		}

		if hasExpectNot {
			expectNotPassed := true
			if cond.ExpectNot.Success || len(cond.ExpectNot.JsonPath) == 0 {
				if len(cond.ExpectNot.JsonPath) == 0 {
					expectNotPassed = (!conditionToolResult.IsError) == cond.ExpectNot.Success
				}
			}
			if len(cond.ExpectNot.JsonPath) > 0 {
				jsonPathPassed, err := we.validateJsonPath(conditionToolResult, cond.ExpectNot.JsonPath, execCtx)
				if err != nil {
					expectNotPassed = true
				} else {
					expectNotPassed = !jsonPathPassed
				}
			}
			conditionPassed = conditionPassed && expectNotPassed
		}
	}

	return conditionPassed, &conditionPassed, conditionResult, conditionTool, nil
}

// evaluateCompositeCondition evaluates the optional condition on a forEach or
// parallel step, recording skipped metadata when it does not pass. It returns
// skip=true when the step should be skipped, or with the outcome that stops
// a dry run whose condition's tool it holds.
func (we *WorkflowExecutor) evaluateCompositeCondition(ctx context.Context, workflowName string, step subStepView, execCtx *executionContext) (bool, stepOutcome, error) {
	if step.Condition == nil {
		return false, stepOutcome{}, nil
	}
	passed, eval, condResult, condTool, err := we.evaluateStepCondition(ctx, workflowName, step, execCtx)
	if err != nil {
		if stop, held := we.stopAtHeldCondition(err, step, execCtx); held {
			return true, stop, nil
		}
		return false, stepOutcome{}, err
	}
	if passed {
		return false, stepOutcome{}, nil
	}
	we.eventCallback.GenerateStepEvent(workflowName, step.ID, "step_skipped", map[string]interface{}{"tool": ""})
	execCtx.stepMetadata = append(execCtx.stepMetadata, stepMetadata{
		ID:                  step.ID,
		Status:              statusSkipped,
		AllowFailure:        step.AllowFailure,
		ConditionEvaluation: eval,
		ConditionResult:     condResult,
		ConditionTool:       condTool,
	})
	return true, stepOutcome{}, nil
}
