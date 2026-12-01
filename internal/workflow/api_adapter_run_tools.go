package workflow

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// The tools of workflow runs, core_workflow_run_*.

// runStatusesText lists the run statuses for argument errors.
const runStatusesText = "queued, running, waiting, completed, failed, cancelled"

// handleRunList handles workflow_run_list (core_workflow_run_list).
func (a *Adapter) handleRunList(ctx context.Context, args map[string]interface{}) (*api.CallToolResult, error) {
	req := &api.ListWorkflowRunsRequest{}
	var problem string
	req.WorkflowName, problem = optionalString(args, "workflow_name", problem)
	req.Subject, problem = optionalString(args, "subject", problem)
	req.Cursor, problem = optionalString(args, "cursor", problem)
	var status string
	status, problem = optionalString(args, api.FieldStatus, problem)
	if _, given := args[api.FieldStatus]; given && problem == "" && !runstore.Status(status).Valid() {
		problem = "status must be one of the enum values: " + runStatusesText
	}
	req.Status = api.WorkflowRunStatus(status)
	if v, given := args[api.FieldDryRun]; given && v != nil && problem == "" {
		dry, ok := v.(bool)
		if !ok {
			problem = api.FieldDryRun + " must be a boolean value"
		}
		req.DryRun = &dry
	}
	if v, given := args["limit"]; given && problem == "" {
		limit, ok := intArg(v)
		switch {
		case !ok:
			problem = "limit must be a number"
		case limit < 1:
			problem = "limit must be at least 1 (minimum value)"
		case limit > runstore.MaxListLimit:
			problem = fmt.Sprintf("limit must be at most %d (maximum value)", runstore.MaxListLimit)
		}
		req.Limit = limit
	}
	if problem != "" {
		return toolError(problem), nil
	}
	resp, err := a.ListWorkflowRuns(ctx, req)
	if err != nil {
		return toolError(fmt.Sprintf("Failed to list workflow runs: %v", err)), nil
	}
	return &api.CallToolResult{Content: []interface{}{resp}}, nil
}

// handleRunGet handles workflow_run_get (core_workflow_run_get).
func (a *Adapter) handleRunGet(ctx context.Context, args map[string]interface{}) (*api.CallToolResult, error) {
	req := &api.GetWorkflowRunRequest{IncludeSteps: true}
	runID, problem := requiredRunID(args)
	req.RunID = runID
	if v, given := args["include_steps"]; given && problem == "" {
		include, ok := v.(bool)
		if !ok {
			problem = "include_steps must be a boolean value"
		}
		req.IncludeSteps = include
	}
	if v, given := args["step_id"]; given && problem == "" {
		stepID, ok := v.(string)
		switch {
		case v == nil:
			problem = "step_id cannot be null"
		case !ok || stepID == "":
			problem = "step_id is invalid: cannot be empty"
		}
		req.StepID = stepID
	}
	if problem != "" {
		return toolError(problem), nil
	}
	run, err := a.GetWorkflowRun(ctx, req)
	if err != nil {
		return toolError(fmt.Sprintf("Failed to get workflow run: %v", err)), nil
	}
	return &api.CallToolResult{Content: []interface{}{run}}, nil
}

// handleRunCancel handles workflow_run_cancel (core_workflow_run_cancel).
func (a *Adapter) handleRunCancel(ctx context.Context, args map[string]interface{}) (*api.CallToolResult, error) {
	runID, problem := requiredRunID(args)
	if problem != "" {
		return toolError(problem), nil
	}
	run, err := a.CancelWorkflowRun(ctx, runID)
	if err != nil {
		return toolError(fmt.Sprintf("Failed to cancel workflow run: %v", err)), nil
	}
	return &api.CallToolResult{Content: []interface{}{run}}, nil
}

// handleRunRetry handles workflow_run_retry (core_workflow_run_retry).
func (a *Adapter) handleRunRetry(ctx context.Context, args map[string]interface{}) (*api.CallToolResult, error) {
	runID, problem := requiredRunID(args)
	if problem != "" {
		return toolError(problem), nil
	}
	run, err := a.RetryWorkflowRun(ctx, runID)
	if err != nil {
		return toolError(fmt.Sprintf("Failed to retry workflow run: %v", err)), nil
	}
	return &api.CallToolResult{Content: []interface{}{run}}, nil
}

// handleRunSignal handles workflow_run_signal (core_workflow_run_signal).
func (a *Adapter) handleRunSignal(ctx context.Context, args map[string]interface{}) (*api.CallToolResult, error) {
	runID, problem := requiredRunID(args)
	name, _ := args["name"].(string)
	if problem == "" && name == "" {
		problem = "name is required"
	}
	if problem != "" {
		return toolError(problem), nil
	}
	run, err := a.SignalWorkflowRun(ctx, &api.SignalWorkflowRunRequest{RunID: runID, Name: name, Data: args["data"]})
	if err != nil {
		return toolError(fmt.Sprintf("Failed to signal workflow run: %v", err)), nil
	}
	return &api.CallToolResult{Content: []interface{}{run}}, nil
}

// requiredRunID reads the run_id argument, or says what is wrong with it.
func requiredRunID(args map[string]interface{}) (string, string) {
	runID, ok := args[api.FieldRunID].(string)
	if !ok || runID == "" {
		return "", "run_id is required"
	}
	return runID, ""
}

// optionalString reads a string argument unless problem is already set,
// and says what is wrong with it. An empty string filters nothing.
func optionalString(args map[string]interface{}, name, problem string) (string, string) {
	v, given := args[name]
	if !given || v == nil || problem != "" {
		return "", problem
	}
	s, ok := v.(string)
	if !ok {
		return "", name + " must be a string"
	}
	return s, ""
}

// intArg reads a JSON number argument.
func intArg(v interface{}) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	}
	return 0, false
}

// toolError is a tool's error result with text.
func toolError(text string) *api.CallToolResult {
	return &api.CallToolResult{Content: []interface{}{text}, IsError: true}
}

// runToolsMetadata are the tools of workflow runs, exposed as
// core_workflow_run_*.
func runToolsMetadata() []api.ToolMetadata {
	runID := api.ArgMetadata{Name: api.FieldRunID, Type: api.ArgTypeString, Required: true, Description: "ID of the workflow run"}
	return []api.ToolMetadata{
		{
			Name:        "workflow_run_list",
			Annotations: api.ReadOnlyAnnotations(),
			Description: "List workflow runs, newest first: the runs you started and the runs of the Workflows you see",
			Args: []api.ArgMetadata{
				{Name: "workflow_name", Type: api.ArgTypeString, Description: "Only the runs of this workflow"},
				{Name: api.FieldStatus, Type: api.ArgTypeString, Description: "Only the runs in this status: " + runStatusesText},
				{Name: "subject", Type: api.ArgTypeString, Description: "Only the runs about this subject"},
				{Name: api.FieldDryRun, Type: api.ArgTypeBoolean, Description: "Only the dry runs (true) or only the live ones (false)"},
				{Name: "limit", Type: api.ArgTypeNumber, Description: "Maximum number of runs to return (1-1000)", Default: runstore.DefaultListLimit},
				{Name: "cursor", Type: api.ArgTypeString, Description: "next_cursor of the previous page"},
			},
		},
		{
			Name:        "workflow_run_get",
			Annotations: api.ReadOnlyAnnotations(),
			Description: "Get a workflow run with its steps; a dry run counts the writes it held (held_writes), each held step shows what it would have sent (held)",
			Args: []api.ArgMetadata{
				runID,
				{Name: "include_steps", Type: api.ArgTypeBoolean, Description: "Include the run's steps", Default: true},
				{Name: "step_id", Type: api.ArgTypeString, Description: "Only the steps with this ID"},
			},
		},
		{
			Name:        "workflow_run_cancel",
			Annotations: api.WriteAnnotations(true, true),
			Description: "Cancel a workflow run and its open children; its onCancel steps run, no onFailure steps.\nA queued or waiting run ends at once (once its onCancel steps ran), a running run before its next step.",
			Args:        []api.ArgMetadata{runID},
		},
		{
			Name:        "workflow_run_signal",
			Annotations: api.WriteAnnotations(false, false),
			Description: "Send a signal to an open workflow run: it sees it as .signals.<name>, and a waiting run wakes at once.\nThe latest signal of each name is .signals.<name> ({data, at}); a wait on a signal takes it.",
			Args: []api.ArgMetadata{
				runID,
				{Name: "name", Type: api.ArgTypeString, Required: true, Description: "The signal's name: letters, digits and underscores"},
				{Name: "data", Type: api.ArgTypeObject, Description: "What the signal carries, as .signals.<name>.data"},
			},
		},
		{
			Name:        "workflow_run_retry",
			Annotations: api.WriteAnnotations(false, false),
			Description: "Retry a failed workflow run from the step that failed, as a new attempt of that step, acting as whoever started it",
			Args:        []api.ArgMetadata{runID},
		},
	}
}
