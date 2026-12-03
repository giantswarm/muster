package workflow

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/jq"
	"github.com/giantswarm/muster/v5/internal/template"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
)

// ToolCaller interface - what we need from the aggregator
type ToolCaller interface {
	CallToolInternal(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error)
}

// EventCallback interface for generating workflow step events
type EventCallback interface {
	// GenerateStepEvent generates an event for a workflow step operation
	GenerateStepEvent(workflowName string, stepID string, eventType string, data map[string]interface{})
}

// NoOpEventCallback provides a no-operation implementation of EventCallback
type NoOpEventCallback struct{}

func (n *NoOpEventCallback) GenerateStepEvent(workflowName string, stepID string, eventType string, data map[string]interface{}) {
	// No operation - events are disabled
}

// Step execution statuses recorded in step metadata and surfaced in results.
const (
	statusCompleted = "completed"
	statusSkipped   = "skipped"
	statusFailed    = "failed"
)

// debugArgKey is a reserved workflow-execution argument that switches the
// response into a verbose debug response: the full {run_id, status,
// steps[]} response (with every recorded step result) plus, when the workflow
// declares an output template, the rendered output template under "output". It is
// consumed by the executor and stripped from the args before validation and
// step execution, so it never collides with a workflow's own arguments and is
// not passed to step tools. See #877.
const debugArgKey = "_debug"

// stepMetadata holds metadata about an executed step for tracking purposes.
// The fields without a JSON name are what a run's state keeps to build its
// response after a restart; the others go into the run's step rows only.
type stepMetadata struct {
	ID                  string      // Original step ID from workflow definition
	Tool                string      // Tool name used in the step
	Output              bool        // Whether the step result is included in the returned document
	Status              string      // Step execution status: "completed", "skipped", "failed"
	AllowFailure        bool        // Whether this step is allowed to fail without failing the workflow
	ConditionEvaluation *bool       // Boolean result of condition evaluation (nil if no condition)
	ConditionResult     interface{} // Actual result from condition tool call (nil if no condition)
	ConditionTool       string      // Tool used for condition evaluation (empty if no condition)
	// ResultKey names the results entry this record's result lives under when
	// it differs from ID: a forEach body step runs once per item under one ID,
	// and its result is kept per iteration as "<id>_<index>" -- without the key
	// every iteration's record would show the last iteration's result.
	ResultKey      string
	Iteration      *int // The forEach iteration this record belongs to (nil outside a loop)
	OuterIteration *int // The outer iteration a nested forEach's record belongs to (nil otherwise)

	// Input is the step's resolved arguments; nil for a skipped step.
	Input map[string]interface{} `json:"-"`
	// StartedAt and EndedAt bound the tool call; nil for a skipped step.
	StartedAt *time.Time `json:"-"`
	EndedAt   *time.Time `json:"-"`
	// Error is why the step failed: its error, or the text of the error
	// result its tool returned.
	Error string `json:"-"`
	// Held is what a dry run kept of the write it held (status held).
	Held *api.WorkflowRunHeldWrite `json:"-"`
	// result is the step's result when it was recorded, for a step whose
	// result key a later round of a repeat reuses; nil reads the result
	// key.
	result interface{}
}

// executionContext holds the state during workflow execution.
type executionContext struct {
	input        map[string]interface{} // Original input arguments
	variables    map[string]interface{} // User-defined variables
	results      map[string]interface{} // Results from previous steps
	templateVars []string               // Track template variables used
	stepMetadata []stepMetadata         // Track step metadata

	// outer is the context a forEach iteration or a parallel sub-step was
	// started from; its first outerRecords step records were made before and
	// stay visible to a fromStep condition. Nil for the workflow's own context.
	outer        *executionContext
	outerRecords int

	// signals are the run's signals as templates see them (.signals), and
	// repeat the round of the repeat running now (.repeat); set on the
	// workflow's own context, read through outer.
	signals map[string]interface{}
	repeat  map[string]interface{}
	// event is the MCP event occurrence templates see as .event: the one
	// a Workflow's subscription renders a run from, or one a wait or
	// cancelWhen checks.
	event map[string]interface{}
}

// latestRecord returns the newest step record with the given id, looking at
// this context's records and then at the ones visible from the outer
// contexts.
func (c *executionContext) latestRecord(id string) (stepMetadata, bool) {
	records := c.stepMetadata
	for ctx := c; ctx != nil; ctx = ctx.outer {
		for i := len(records) - 1; i >= 0; i-- {
			if records[i].ID == id {
				return records[i], true
			}
		}
		if ctx.outer != nil {
			records = ctx.outer.stepMetadata[:ctx.outerRecords]
		}
	}
	return stepMetadata{}, false
}

// WorkflowExecutor executes workflow steps
type WorkflowExecutor struct {
	toolCaller    ToolCaller
	template      *template.Engine
	eventCallback EventCallback
	jq            jq.Cache
	// now is the time steps are recorded at.
	now func() time.Time
	// listTools lists the tools the caller of ctx sees, with their
	// annotations: a dry run holds the calls of those not read-only.
	listTools func(ctx context.Context) []mcp.Tool
}

// NewWorkflowExecutor creates a new workflow executor
func NewWorkflowExecutor(toolCaller ToolCaller, eventCallback EventCallback) *WorkflowExecutor {
	if eventCallback == nil {
		eventCallback = &NoOpEventCallback{}
	}
	return &WorkflowExecutor{
		toolCaller:    toolCaller,
		template:      template.New(),
		eventCallback: eventCallback,
		now:           func() time.Time { return clock.Now().UTC().Truncate(time.Microsecond) },
		listTools:     listTools,
	}
}

// ExecuteWorkflow executes a workflow with the given arguments from its first
// step to its end, keeping nothing: a run of the run store goes through
// begin and run instead.
func (we *WorkflowExecutor) ExecuteWorkflow(ctx context.Context, workflow *api.Workflow, args map[string]interface{}) (*mcp.CallToolResult, error) {
	st, err := we.begin(workflow, args)
	if err != nil {
		return nil, err
	}
	end := we.run(ctx, workflow, st, nil)
	return end.result, end.err
}

// begin validates the arguments of a new run of workflow, applying their
// defaults, and returns the run's initial state. The reserved _debug and
// _dryRun arguments are taken out of args first; the driver reads _dryRun
// before.
func (we *WorkflowExecutor) begin(workflow *api.Workflow, args map[string]interface{}) (*runState, error) {
	if args == nil {
		args = make(map[string]interface{})
	}

	// Log required args for debugging. Argument values are user data and can
	// carry credentials, so only the names are logged.
	var requiredArgs []string
	for name, arg := range workflow.Args {
		if arg.Required {
			requiredArgs = append(requiredArgs, name)
		}
	}
	slices.Sort(requiredArgs)
	logging.Debug("WorkflowExecutor", "ExecuteWorkflow called with workflow=%s, args=%s, required=%v", workflow.Name, logging.KeyNames(args), requiredArgs)
	logging.Debug("WorkflowExecutor", "Executing workflow %s with %d steps", workflow.Name, len(workflow.Steps))

	// Pull the reserved toggles out of args before validation/execution so
	// they neither collide with workflow args nor reach step tools (#877).
	debug := takeReservedFlag(args, debugArgKey)
	takeReservedFlag(args, api.DryRunArgKey)

	// Validate inputs against args definition (this applies default values to args)
	if err := we.validateInputs(workflow.Args, args); err != nil {
		logging.Error("WorkflowExecutor", err, "Input validation failed for workflow %s", workflow.Name)
		return nil, fmt.Errorf("input validation failed: %w", err)
	}
	return newRunState(args, debug), nil
}

// runHooks are told about a run's progress, so it can be kept: the driver
// commits the run's state around every top-level step.
type runHooks interface {
	// beforeStep is told the run is about to start top-level step st.Next. A
	// non-nil end stops the run there (cancelled, or its lease lost).
	beforeStep(ctx context.Context, st *runState) *runEnd
	// afterStep is told the step ended (st.Next already points past it),
	// the step records it made and the attempt it ran as. A non-nil end
	// stops the run.
	afterStep(ctx context.Context, st *runState, records []stepMetadata, attempt int) *runEnd
}

// runEnd is how a run ended: what the workflow_<name> call returns, and
// whether the run failed and why.
type runEnd struct {
	result *mcp.CallToolResult
	err    error
	// failed marks a failed run: a step that failed without allowFailure,
	// a step error, or an output template that did not render. The call
	// itself may still return a result without error (a step's error
	// result), as it always has.
	failed  bool
	failure string
	// cancelled marks a run stopped by a cancel request or cancelWhen.
	cancelled bool
	// suspended is set when a step made the run wait: the run is not over,
	// and goes on when it is woken.
	suspended *suspension
	// queued says why a run with limits that was just created is queued
	// rather than running: a limit holds it, or a worker is to drive it.
	queued string
	// records are the step records made since the last afterStep: those of
	// a failed step and of the onFailure steps.
	records []stepMetadata
}

// run executes workflow's top-level steps from st.Next on, in the state st
// holds, and builds the response once they are done. hooks may be nil.
func (we *WorkflowExecutor) run(ctx context.Context, workflow *api.Workflow, st *runState, hooks runHooks) runEnd {
	execCtx := st.context()
	logging.Debug("WorkflowExecutor", "Initial execution context: input=%s", logging.KeyNames(execCtx.input))

	for st.Next < len(workflow.Steps) {
		i := st.Next
		step := workflow.Steps[i]
		if hooks != nil {
			if end := hooks.beforeStep(ctx, st); end != nil {
				return *end
			}
		}
		logging.Debug("WorkflowExecutor", "Executing step %d/%d: %s, tool: %s", i+1, len(workflow.Steps), step.ID, step.Tool)
		stepCtx := withRunCalls(ctx, st)
		first := len(execCtx.stepMetadata)

		// Dispatch by step kind: forEach loop, parallel group, a step that
		// may make the run wait (wait, repeat, workflow) or end it, or plain
		// tool call.
		var outcome stepOutcome
		var err error
		switch {
		case step.ForEach != nil:
			outcome, err = we.runForEach(stepCtx, workflow.Name, step, execCtx)
		case len(step.Parallel) > 0:
			outcome, err = we.runParallel(stepCtx, workflow.Name, step, execCtx)
		case isLongStep(step):
			outcome, err = we.runLong(stepCtx, longRunOf(hooks), workflow.Name, step, &st.Progress, execCtx, st)
		default:
			outcome, err = we.runStep(stepCtx, workflow.Name, plainStepView(step), execCtx)
		}
		if err != nil || outcome.stop {
			st.Progress = nil
		}
		if outcome.suspend != nil {
			st.sync(execCtx)
			return runEnd{suspended: outcome.suspend, records: execCtx.stepMetadata[first:]}
		}
		if outcome.dry != nil {
			return we.stopped(workflow, execCtx, st, outcome.dry, execCtx.stepMetadata[first:])
		}

		// A Go error (e.g. argument or condition resolution failure) is fatal;
		// run best-effort cleanup before surfacing it, mirroring step failures.
		if err != nil {
			we.runOnFailure(withRunCalls(ctx, st), workflow, execCtx)
			return runEnd{err: err, failed: true, failure: err.Error(), records: execCtx.stepMetadata[first:]}
		}
		if outcome.stop {
			result, err := we.failWorkflow(withRunCalls(ctx, st), workflow, execCtx, outcome)
			return runEnd{result: result, err: err, failed: true, failure: stopReason(step.ID, outcome, err),
				records: execCtx.stepMetadata[first:]}
		}
		// Only plain tool steps surface a single result to merge at the end.
		if outcome.result != nil {
			st.noteLast(step.ID, outcome.result)
		}
		attempt := st.attempt()
		st.Next, st.Attempt, st.Waiting = i+1, 0, nil
		if outcome.end {
			st.Next = len(workflow.Steps)
		}
		st.sync(execCtx)
		if hooks != nil {
			if end := hooks.afterStep(ctx, st, execCtx.stepMetadata[first:], attempt); end != nil {
				return *end
			}
		}
	}
	return we.finish(workflow, execCtx, st)
}

// stopReason says why a stopped step failed the run.
func stopReason(stepID string, outcome stepOutcome, err error) string {
	if err != nil {
		return err.Error()
	}
	text := firstText(outcome.result)
	if text == "" {
		return fmt.Sprintf("step %s returned an error result", stepID)
	}
	return fmt.Sprintf("step %s returned an error result: %s", stepID, text)
}
