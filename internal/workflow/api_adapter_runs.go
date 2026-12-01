package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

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

	if task := api.WorkflowTaskFrom(ctx); task.Claim() {
		return a.startTask(ctx, task, workflow, args), nil
	}

	run, end := a.runs.start(ctx, workflow, args)
	if run != nil && end.queued != "" {
		// A limit holds the run, or a worker drives it.
		a.generateCRDEvent(workflowName, events.ReasonWorkflowRunStarted, events.EventData{Operation: opExecute, StepCount: len(workflow.Steps), RunID: run.ID})
		return &api.CallToolResult{Content: []interface{}{queuedAnswer(run, end.queued)}}, nil
	}
	if run != nil && end.suspended != nil {
		// The run waits and goes on without the caller.
		a.generateCRDEvent(workflowName, events.ReasonWorkflowRunStarted, events.EventData{Operation: opExecute, StepCount: len(workflow.Steps), RunID: run.ID})
		return &api.CallToolResult{Content: []interface{}{waitingAnswer(run, end.suspended)}}, nil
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
			result = withRunID(result, run.ID, run.DryRun)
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

// startTask starts the run of a task-augmented call, which goes on without
// the caller, and names it to the task; the call is answered with the task.
// A run that could not start (its arguments do not validate, the store
// failed) is answered as an inline call would be.
func (a *Adapter) startTask(ctx context.Context, task *api.WorkflowTask, workflow *api.Workflow, args map[string]interface{}) *api.CallToolResult {
	run, end := a.runs.startDetached(ctx, workflow, args)
	if run == nil || end.failed {
		failure := end.failure
		if end.err != nil {
			failure = end.err.Error()
		}
		return &api.CallToolResult{Content: []interface{}{failure}, IsError: true}
	}
	task.Started(run.ID, run.CreatedAt)
	a.generateCRDEvent(workflow.Name, events.ReasonWorkflowRunStarted, events.EventData{Operation: opExecute, StepCount: len(workflow.Steps), RunID: run.ID})
	if end.queued != "" {
		return &api.CallToolResult{Content: []interface{}{queuedAnswer(run, end.queued)}}
	}
	return &api.CallToolResult{Content: []interface{}{runAnswer(run, map[string]interface{}{api.FieldStatus: api.WorkflowRunRunning})}}
}

// waitingAnswer is what a workflow_<name> call whose run waits returns:
// the run, its status and what it waits for, until when.
func waitingAnswer(run *runstore.Run, s *suspension) string {
	wait := s.wait
	if wait.NextCheck == nil && s.wakeAt != nil && (wait.Deadline == nil || s.wakeAt.Before(*wait.Deadline)) {
		wait.NextCheck = s.wakeAt
	}
	return runAnswer(run, map[string]interface{}{api.FieldStatus: api.WorkflowRunWaiting, "waiting": wait})
}

// queuedAnswer is what a workflow_<name> call whose run is queued returns:
// the run, its status and why it is queued.
func queuedAnswer(run *runstore.Run, why string) string {
	return runAnswer(run, map[string]interface{}{api.FieldStatus: api.WorkflowRunQueued, "waiting": api.WorkflowRunWait{For: why}})
}

// runAnswer is fields of a run that goes on without the caller, with the
// run's ID and, for a dry run, dry_run.
func runAnswer(run *runstore.Run, fields map[string]interface{}) string {
	fields[api.FieldRunID] = run.ID
	if run.DryRun {
		fields[api.FieldDryRun] = true
	}
	body, _ := json.Marshal(fields)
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

// withRunID names the run in a workflow's response, and marks a dry run's:
// under run_id (and dry_run) in a JSON object response, else in a content
// of its own.
func withRunID(result *mcp.CallToolResult, runID string, dryRun bool) *mcp.CallToolResult {
	fields := map[string]interface{}{api.FieldRunID: runID}
	if dryRun {
		fields[api.FieldDryRun] = true
	}
	if len(result.Content) == 1 {
		if text, ok := result.Content[0].(mcp.TextContent); ok {
			var object map[string]interface{}
			if json.Unmarshal([]byte(text.Text), &object) == nil && object != nil {
				maps.Copy(object, fields)
				if body, err := json.Marshal(object); err == nil {
					result.Content[0] = mcp.NewTextContent(string(body))
					return result
				}
			}
		}
	}
	body, _ := json.Marshal(fields)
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

// AwaitWorkflowRun implements api.WorkflowHandler.
func (a *Adapter) AwaitWorkflowRun(ctx context.Context, runID string) (*api.WorkflowRun, error) {
	return a.runs.await(ctx, runID)
}

// SignalWorkflowRun implements api.WorkflowHandler.
func (a *Adapter) SignalWorkflowRun(ctx context.Context, req *api.SignalWorkflowRunRequest) (*api.WorkflowRun, error) {
	return a.runs.signal(ctx, req)
}
