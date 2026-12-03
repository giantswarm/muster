package aggregator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
)

// MCP tasks (revision 2025-11-25) of workflow runs. mcp-go keeps the tasks
// it serves in its own process; a workflow run is a task whose ID is the
// run's, kept in the run store, so this handler, in front of mcp-go's
// Streamable HTTP server, serves them itself:
//
//   - A task-augmented call_tool of a workflow_<name> tool goes on to mcp-go
//     as a plain call -- through every gate a call passes -- carrying an
//     api.WorkflowTask: the workflow starts its run without waiting for it,
//     and the call is answered with the task (taskWriter).
//   - tasks/get, tasks/result and tasks/cancel of a run the caller sees, and
//     tasks/list (the caller's runs), are answered from the run store, on
//     any replica and after a restart.
//
// A task-augmented call_tool of any other tool is answered as a plain call.
// Every other request goes to mcp-go unchanged. The stdio and SSE
// transports serve no workflow tasks: there mcp-go runs a task-augmented
// call as a task of its own process.

// taskPollInterval is the interval between polls a task suggests.
const taskPollInterval = 5 * time.Second

// rpcMessage is the part of a JSON-RPC request the handler routes on.
type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// workflowTasks returns next behind the handler of workflow tasks.
func (a *AggregatorServer) workflowTasks(next http.Handler) http.Handler {
	return &workflowTaskHandler{next: next}
}

type workflowTaskHandler struct {
	next http.Handler
}

func (h *workflowTaskHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Body == nil {
		h.next.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
	var msg rpcMessage
	// Most requests are not about tasks: they go on undecoded.
	if err != nil || len(body) > maxRequestBodyBytes || !bytes.Contains(body, []byte(`"task`)) ||
		json.Unmarshal(body, &msg) != nil || len(msg.ID) == 0 || string(msg.ID) == "null" {
		h.next.ServeHTTP(w, r)
		return
	}
	workflows := api.GetWorkflow()
	ctx := httpRequestContext(r.Context(), r)
	served := false
	switch mcp.MCPMethod(msg.Method) {
	case mcp.MethodToolsCall:
		h.serveCall(w, r, msg, body)
		return
	case mcp.MethodTasksGet, mcp.MethodTasksResult, mcp.MethodTasksCancel:
		served = workflows != nil && serveTask(ctx, w, workflows, msg)
	case mcp.MethodTasksList:
		served = workflows != nil && serveTaskList(ctx, w, workflows, msg)
	}
	if !served {
		h.next.ServeHTTP(w, r)
	}
}

// serveCall passes a call on without its task: a call of a workflow tool
// carrying an api.WorkflowTask, answered with the task once its run
// started.
func (h *workflowTaskHandler) serveCall(w http.ResponseWriter, r *http.Request, msg rpcMessage, body []byte) {
	var params map[string]json.RawMessage
	if json.Unmarshal(msg.Params, &params) != nil || params["task"] == nil {
		h.next.ServeHTTP(w, r)
		return
	}
	delete(params, "task")
	var request map[string]json.RawMessage
	_ = json.Unmarshal(body, &request)
	request["params"], _ = json.Marshal(params)
	body, _ = json.Marshal(request)
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	if !callsWorkflow(params) {
		h.next.ServeHTTP(w, r)
		return
	}
	task := &api.WorkflowTask{}
	tw := &taskWriter{w: w, id: msg.ID, task: task}
	h.next.ServeHTTP(tw, r.WithContext(api.WithWorkflowTask(r.Context(), task)))
	tw.finish()
}

// callsWorkflow reports whether call_tool's params call a workflow_<name>
// tool.
func callsWorkflow(params map[string]json.RawMessage) bool {
	var name string
	var args struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(params["name"], &name) != nil || name != "call_tool" || json.Unmarshal(params["arguments"], &args) != nil {
		return false
	}
	tool := strings.TrimPrefix(args.Name, "core_")
	return strings.HasPrefix(tool, "workflow_") && !api.IsWorkflowManagementTool(tool)
}

// serveTask answers tasks/get, tasks/result or tasks/cancel of a run the
// caller sees, and reports false for any other task.
func serveTask(ctx context.Context, w http.ResponseWriter, workflows api.WorkflowHandler, msg rpcMessage) bool {
	var p struct {
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal(msg.Params, &p) != nil || p.TaskID == "" {
		return false
	}
	run, err := workflows.GetWorkflowRun(ctx, &api.GetWorkflowRunRequest{RunID: p.TaskID})
	if err != nil {
		return false
	}
	switch mcp.MCPMethod(msg.Method) {
	case mcp.MethodTasksGet:
		writeRPC(w, msg.ID, mcp.GetTaskResult{Task: taskOf(run)}, nil)
	case mcp.MethodTasksCancel:
		if _, err := workflows.CancelWorkflowRun(ctx, p.TaskID); err != nil {
			writeRPC(w, msg.ID, nil, &mcp.JSONRPCErrorDetails{Code: mcp.INVALID_PARAMS, Message: "Cannot cancel task: " + err.Error()})
			return true
		}
		if run, err = workflows.GetWorkflowRun(ctx, &api.GetWorkflowRunRequest{RunID: p.TaskID}); err != nil {
			writeRPC(w, msg.ID, nil, &mcp.JSONRPCErrorDetails{Code: mcp.INTERNAL_ERROR, Message: err.Error()})
			return true
		}
		writeRPC(w, msg.ID, mcp.CancelTaskResult{Task: taskOf(run)}, nil)
	default:
		ended, err := workflows.AwaitWorkflowRun(ctx, p.TaskID)
		if err != nil {
			writeRPC(w, msg.ID, nil, &mcp.JSONRPCErrorDetails{Code: mcp.INTERNAL_ERROR, Message: err.Error()})
			return true
		}
		writeRPC(w, msg.ID, taskResultOf(ended), nil)
	}
	return true
}

// serveTaskList answers tasks/list with the runs the caller started.
func serveTaskList(ctx context.Context, w http.ResponseWriter, workflows api.WorkflowHandler, msg rpcMessage) bool {
	var p struct {
		Cursor string `json:"cursor"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	page, err := workflows.ListWorkflowRuns(ctx, &api.ListWorkflowRunsRequest{Cursor: p.Cursor, Mine: true})
	if err != nil {
		writeRPC(w, msg.ID, nil, &mcp.JSONRPCErrorDetails{Code: mcp.INVALID_PARAMS, Message: err.Error()})
		return true
	}
	tasks := make([]mcp.Task, 0, len(page.Runs))
	for _, run := range page.Runs {
		tasks = append(tasks, taskOf(&api.WorkflowRun{WorkflowRunSummary: run}))
	}
	result := mcp.ListTasksResult{Tasks: tasks}
	result.NextCursor = mcp.Cursor(page.NextCursor)
	writeRPC(w, msg.ID, result, nil)
	return true
}

// taskOf is a run as a task: queued, running and waiting runs are working.
func taskOf(run *api.WorkflowRun) mcp.Task {
	status, message := mcp.TaskStatusWorking, string(run.Status)
	switch run.Status {
	case api.WorkflowRunCompleted:
		status, message = mcp.TaskStatusCompleted, ""
	case api.WorkflowRunFailed:
		status, message = mcp.TaskStatusFailed, run.Error
	case api.WorkflowRunCancelled:
		status, message = mcp.TaskStatusCancelled, run.Error
	case api.WorkflowRunWaiting, api.WorkflowRunQueued:
		if run.Waiting != nil {
			message = "waiting for " + run.Waiting.For
		}
	}
	updated := run.CreatedAt
	if run.StartedAt != nil {
		updated = *run.StartedAt
	}
	if run.EndedAt != nil {
		updated = *run.EndedAt
	}
	poll := taskPollInterval.Milliseconds()
	return mcp.Task{
		TaskId: run.RunID, Status: status, StatusMessage: message,
		CreatedAt: run.CreatedAt.Format(time.RFC3339Nano), LastUpdatedAt: updated.Format(time.RFC3339Nano),
		PollInterval: &poll,
	}
}

// taskResultOf is what tasks/result answers for an ended run: what its
// workflow_<name> call returns -- its result with the run's ID under run_id
// -- or, for a run that failed or was cancelled, an error result naming the
// run and why.
func taskResultOf(run *api.WorkflowRun) mcp.TaskResultResult {
	var body []byte
	isError := run.Status != api.WorkflowRunCompleted
	if object, ok := run.Result.(map[string]interface{}); ok && !isError {
		object[api.FieldRunID] = run.RunID
		body, _ = json.Marshal(object)
	} else {
		answer := map[string]interface{}{api.FieldRunID: run.RunID, api.FieldStatus: run.Status}
		if isError {
			answer[api.FieldError] = run.Error
		} else if run.Result != nil {
			answer["result"] = run.Result
		}
		body, _ = json.Marshal(answer)
	}
	result := mcp.TaskResultResult{Content: []mcp.Content{mcp.NewTextContent(string(body))}, IsError: isError}
	result.Meta = mcp.WithRelatedTask(run.RunID)
	return result
}

// writeRPC writes a JSON-RPC answer: result, or rpcErr when set.
func writeRPC(w http.ResponseWriter, id json.RawMessage, result interface{}, rpcErr *mcp.JSONRPCErrorDetails) {
	answer := map[string]interface{}{"jsonrpc": mcp.JSONRPC_VERSION, "id": id}
	if rpcErr != nil {
		answer["error"] = rpcErr
	} else {
		answer["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}
