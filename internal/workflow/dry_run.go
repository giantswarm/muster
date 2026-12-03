package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"

	"github.com/mark3labs/mcp-go/mcp"
)

// Dry runs. A run is dry when its workflow says so (spec.dryRun), when the
// workflow_<name> call that starts it passes _dryRun, or when its parent is
// dry. A dry run is driven like any run, by the same driver and executor;
// only its writes are held. A write is a call of a tool whose readOnlyHint
// is not true as the run's starter sees the tool: it is not made, and its
// step is recorded as held, with the arguments the call would have carried,
// its idempotency key and the tool's hints. The step's result is its dryRun
// answer; without one the run ends right there, as completed, its result
// naming the step it stopped at.

const (
	// statusHeld is the status of a step whose write a dry run held.
	statusHeld = "held"
	// dryRunStoppedField names, in the result of a dry run that stopped,
	// the step it stopped at.
	dryRunStoppedField = "dry_run_stopped_at"
	// noAnswer is why a dry run stops at a write it holds without an
	// answer.
	noAnswer = "a write without a dry-run answer"
)

// dryStop is the step a dry run stopped at, and why.
type dryStop struct {
	step   string
	reason string
}

func (s *dryStop) message() string {
	return fmt.Sprintf("dry run stopped at %s: %s", s.step, s.reason)
}

// toolCatalogue is the tools a run's starter sees with their annotations,
// listed once per drive of the run, when a dry run first decides whether a
// call writes.
type toolCatalogue struct {
	once  sync.Once
	tools map[string]mcp.ToolAnnotation
}

// annotations returns the annotations of tool as the caller of ctx sees it,
// listing the caller's tools with list on the first call; none for a tool
// the caller does not see.
func (c *toolCatalogue) annotations(ctx context.Context, list func(context.Context) []mcp.Tool, tool string) mcp.ToolAnnotation {
	c.once.Do(func() {
		c.tools = map[string]mcp.ToolAnnotation{}
		for _, t := range list(ctx) {
			c.tools[t.Name] = t.Annotations
		}
	})
	return c.tools[tool]
}

// listTools lists the tools the caller of ctx sees, with their annotations:
// a server's as it lists them to the caller, muster's own as declared, and
// a workflow_<name> tool read-only only when every tool it calls is. None
// without an aggregator.
func listTools(ctx context.Context) []mcp.Tool {
	provider := api.GetMetaToolsDataProvider()
	if provider == nil {
		return nil
	}
	return provider.ListToolsForContext(ctx)
}

// heldWrite returns what a dry run keeps of the call of tool by step that it
// holds; nil when the run of ctx is not dry, or when the tool declares
// readOnlyHint as the run's starter sees it. A missing hint is a write, the
// MCP default, and so is a tool the starter does not see.
func (we *WorkflowExecutor) heldWrite(ctx context.Context, step, tool string) *api.WorkflowRunHeldWrite {
	scope, ok := ctx.Value(callScopeKey{}).(callScope)
	if !ok || !scope.dry {
		return nil
	}
	a := scope.tools.annotations(ctx, we.listTools, tool)
	if a.ReadOnlyHint != nil && *a.ReadOnlyHint {
		return nil
	}
	key, _ := idempotencyKey(ctx, step)
	return &api.WorkflowRunHeldWrite{
		IdempotencyKey:  key,
		DestructiveHint: a.DestructiveHint == nil || *a.DestructiveHint,
		IdempotentHint:  a.IdempotentHint != nil && *a.IdempotentHint,
		Position:        scope.next,
	}
}

// holdStep records tool step s, whose call with args a dry run holds, and
// takes its dryRun answer, rendered like its arguments, as its result:
// later steps see it as .results.<id>, as they would see the tool's (no
// paginate or jq applies). Without an answer the run stops at the step.
func (we *WorkflowExecutor) holdStep(s subStepView, args map[string]interface{}, held *api.WorkflowRunHeldWrite, record stepMetadata, execCtx *executionContext) (stepOutcome, error) {
	now := we.now()
	record.Status, record.Input, record.StartedAt, record.EndedAt, record.Held = statusHeld, args, &now, &now, held
	if s.DryRun == nil {
		execCtx.stepMetadata = append(execCtx.stepMetadata, record)
		return stepOutcome{stop: true, dry: &dryStop{step: s.ID, reason: noAnswer}}, nil
	}
	rendered, err := we.resolveValue(s.DryRun, execCtx)
	if err != nil {
		return stepOutcome{}, fmt.Errorf("failed to render the dryRun answer of step %s: %w", s.ID, err)
	}
	// The answer stands in for a tool's result, which arrives as JSON.
	text, err := json.Marshal(rendered)
	if err != nil {
		return stepOutcome{}, fmt.Errorf("the dryRun answer of step %s is no JSON value: %w", s.ID, err)
	}
	result := mcp.NewToolResultText(string(text))
	held.Answered = true
	execCtx.results[s.ID] = parseResultContent(result)
	execCtx.stepMetadata = append(execCtx.stepMetadata, record)
	return stepOutcome{result: result}, nil
}

// heldCondition is the error of a condition whose tool a dry run holds:
// without the call there is nothing to tell the condition by.
type heldCondition struct {
	tool string
	args map[string]interface{}
	held *api.WorkflowRunHeldWrite
}

func (h *heldCondition) Error() string {
	return "the condition's tool " + h.tool + " is a write, which a dry run holds"
}

// stopAtHeldCondition records the condition call of step s that a dry run
// held, and returns the outcome that stops the run there; false when err is
// not a held condition.
func (we *WorkflowExecutor) stopAtHeldCondition(err error, s subStepView, execCtx *executionContext) (stepOutcome, bool) {
	var h *heldCondition
	if !errors.As(err, &h) {
		return stepOutcome{}, false
	}
	now := we.now()
	execCtx.stepMetadata = append(execCtx.stepMetadata, stepMetadata{ID: s.ID, Tool: h.tool, Status: statusHeld,
		AllowFailure: s.AllowFailure, Input: h.args, StartedAt: &now, EndedAt: &now, Held: h.held})
	return stepOutcome{stop: true, dry: &dryStop{step: s.ID, reason: noAnswer}}, true
}

// stopped ends a dry run that stopped: it completes with the default
// response, which names the step it stopped at and why.
func (we *WorkflowExecutor) stopped(workflow *api.Workflow, execCtx *executionContext, st *runState, stop *dryStop, records []stepMetadata) runEnd {
	resp := we.buildResponse(workflow, execCtx, statusCompleted, st.Debug, map[string]interface{}{
		dryRunStoppedField: stop.step,
		api.FieldMessage:   stop.message(),
	})
	return runEnd{result: marshalResponse(resp, false), records: records}
}

// stoppedAt returns the step a dry run that ended stopped at, "" for a run
// that did not stop.
func stoppedAt(run *runstore.Run) string {
	if !run.DryRun || run.Status != runstore.StatusCompleted {
		return ""
	}
	var result map[string]interface{}
	if json.Unmarshal(run.Result, &result) != nil {
		return ""
	}
	step, _ := result[dryRunStoppedField].(string)
	return step
}

// takeReservedFlag reads and removes a reserved boolean argument (_debug,
// _dryRun) from args: true or "true".
func takeReservedFlag(args map[string]interface{}, key string) bool {
	v, ok := args[key]
	if !ok {
		return false
	}
	delete(args, key)
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true"
	default:
		return false
	}
}
