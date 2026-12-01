package workflow

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/events"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"

	"github.com/mark3labs/mcp-go/mcp"
)

// ExecuteWorkflow starts a run of the workflow as the caller of ctx and
// drives it to its end: the result is what the workflow_<name> call
// returns, with the run's ID under run_id.
func (a *Adapter) ExecuteWorkflow(ctx context.Context, workflowName string, args map[string]interface{}) (*api.CallToolResult, error) {
	workflowCRD, err := a.client.GetWorkflow(ctx, workflowName, a.namespace)
	if err != nil {
		return &api.CallToolResult{
			Content: []interface{}{fmt.Sprintf("workflow %s not found", workflowName)},
			IsError: true,
		}, nil
	}
	workflow := a.convertCRDToWorkflow(workflowCRD)

	if missingTools := a.findMissingTools(ctx, workflow); len(missingTools) > 0 {
		a.generateCRDEvent(workflowName, events.ReasonWorkflowUnavailable, events.EventData{
			Operation: opExecute,
			ToolNames: missingTools,
		})
		return &api.CallToolResult{
			Content: []interface{}{fmt.Sprintf("workflow %s is not available (missing required tools)", workflowName)},
			IsError: true,
		}, nil
	}

	run, end := a.runs.start(ctx, workflow, args)
	if run != nil && end.suspended != nil {
		// The run waits and goes on without the caller.
		a.generateCRDEvent(workflowName, events.ReasonWorkflowRunStarted, events.EventData{Operation: opExecute, StepCount: len(workflow.Steps), RunID: run.ID})
		return &api.CallToolResult{Content: []interface{}{waitingAnswer(run.ID, end.suspended)}}, nil
	}
	eventData := events.EventData{Operation: opExecute, StepCount: len(workflow.Steps)}
	result := end.result
	if run != nil {
		eventData.RunID = run.ID
		if run.StartedAt != nil && run.EndedAt != nil {
			eventData.Duration = run.EndedAt.Sub(*run.StartedAt)
		}
		a.generateCRDEvent(workflowName, events.ReasonWorkflowRunStarted, events.EventData{Operation: opExecute, StepCount: len(workflow.Steps), RunID: run.ID})
		switch {
		case result != nil:
			result = withRunID(result, run.ID)
		case end.err != nil:
			body, _ := json.Marshal(map[string]string{api.FieldRunID: run.ID, api.FieldError: end.err.Error()})
			result = &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(string(body))}, IsError: true}
		}
	}

	switch {
	case end.cancelled:
		a.generateCRDEvent(workflowName, events.ReasonWorkflowRunCancelled, eventData)
	case end.failed:
		eventData.Error = end.failure
		a.generateCRDEvent(workflowName, events.ReasonWorkflowRunFailed, eventData)
	default:
		a.generateCRDEvent(workflowName, events.ReasonWorkflowRunCompleted, eventData)
	}

	if end.err != nil && result == nil {
		return &api.CallToolResult{Content: []interface{}{end.err.Error()}, IsError: true}, nil
	}
	return &api.CallToolResult{Content: apiContent(result), IsError: result.IsError || end.err != nil}, nil
}

// waitingAnswer is what a workflow_<name> call whose run waits returns:
// the run, its status and what it waits for, until when.
func waitingAnswer(runID string, s *suspension) string {
	wait := s.wait
	if wait.NextCheck == nil && s.wakeAt != nil && (wait.Deadline == nil || s.wakeAt.Before(*wait.Deadline)) {
		wait.NextCheck = s.wakeAt
	}
	body, _ := json.Marshal(map[string]interface{}{
		api.FieldRunID:  runID,
		api.FieldStatus: api.WorkflowRunWaiting,
		"waiting":       wait,
	})
	return string(body)
}

// apiContent converts MCP content to the API's: text as strings.
func apiContent(result *mcp.CallToolResult) []interface{} {
	content := make([]interface{}, 0, len(result.Content))
	for _, c := range result.Content {
		if text, ok := c.(mcp.TextContent); ok {
			content = append(content, text.Text)
		} else {
			content = append(content, c)
		}
	}
	return content
}

// withRunID names the run in a workflow's response: under run_id in a
// JSON object response, else in a content of its own.
func withRunID(result *mcp.CallToolResult, runID string) *mcp.CallToolResult {
	if len(result.Content) == 1 {
		if text, ok := result.Content[0].(mcp.TextContent); ok {
			var object map[string]interface{}
			if json.Unmarshal([]byte(text.Text), &object) == nil && object != nil {
				object[api.FieldRunID] = runID
				if body, err := json.Marshal(object); err == nil {
					result.Content[0] = mcp.NewTextContent(string(body))
					return result
				}
			}
		}
	}
	body, _ := json.Marshal(map[string]string{api.FieldRunID: runID})
	result.Content = append(result.Content, mcp.NewTextContent(string(body)))
	return result
}

// ListWorkflowRuns implements api.WorkflowHandler.
func (a *Adapter) ListWorkflowRuns(ctx context.Context, req *api.ListWorkflowRunsRequest) (*api.ListWorkflowRunsResponse, error) {
	return a.runs.list(ctx, req)
}

// GetWorkflowRun implements api.WorkflowHandler.
func (a *Adapter) GetWorkflowRun(ctx context.Context, req *api.GetWorkflowRunRequest) (*api.WorkflowRun, error) {
	return a.runs.get(ctx, req)
}

// CancelWorkflowRun implements api.WorkflowHandler.
func (a *Adapter) CancelWorkflowRun(ctx context.Context, runID string) (*api.WorkflowRun, error) {
	run, err := a.runs.cancel(ctx, runID)
	if err == nil && run.Status == api.WorkflowRunCancelled {
		a.generateCRDEvent(run.WorkflowName, events.ReasonWorkflowRunCancelled, events.EventData{RunID: run.RunID})
	}
	return run, err
}

// RetryWorkflowRun implements api.WorkflowHandler.
func (a *Adapter) RetryWorkflowRun(ctx context.Context, runID string) (*api.WorkflowRun, error) {
	return a.runs.retry(ctx, runID)
}

// SignalWorkflowRun implements api.WorkflowHandler.
func (a *Adapter) SignalWorkflowRun(ctx context.Context, req *api.SignalWorkflowRunRequest) (*api.WorkflowRun, error) {
	return a.runs.signal(ctx, req)
}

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
				{Name: "limit", Type: api.ArgTypeNumber, Description: "Maximum number of runs to return (1-1000)", Default: runstore.DefaultListLimit},
				{Name: "cursor", Type: api.ArgTypeString, Description: "next_cursor of the previous page"},
			},
		},
		{
			Name:        "workflow_run_get",
			Annotations: api.ReadOnlyAnnotations(),
			Description: "Get a workflow run with its steps",
			Args: []api.ArgMetadata{
				runID,
				{Name: "include_steps", Type: api.ArgTypeBoolean, Description: "Include the run's steps", Default: true},
				{Name: "step_id", Type: api.ArgTypeString, Description: "Only the steps with this ID"},
			},
		},
		{
			Name:        "workflow_run_cancel",
			Annotations: api.WriteAnnotations(true, true),
			Description: "Cancel a workflow run and its open child runs: a queued or waiting run at once, a running run before its next step; its onCancel steps run first, no onFailure steps",
			Args:        []api.ArgMetadata{runID},
		},
		{
			Name:        "workflow_run_signal",
			Annotations: api.WriteAnnotations(false, false),
			Description: "Send a signal to an open workflow run: the run sees the latest signal of each name as .signals.<name> ({data, at}), and a waiting run wakes at once to check again",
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
