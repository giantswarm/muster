package aggregator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// taskRuns is a workflow handler that knows a fixed set of runs.
type taskRuns struct {
	api.WorkflowHandler
	runs      map[string]*api.WorkflowRun
	cancelErr error
	listed    *api.ListWorkflowRunsRequest
}

func (f *taskRuns) GetWorkflowRun(_ context.Context, req *api.GetWorkflowRunRequest) (*api.WorkflowRun, error) {
	if run, ok := f.runs[req.RunID]; ok {
		return run, nil
	}
	return nil, errors.New("workflow run not found")
}

func (f *taskRuns) CancelWorkflowRun(_ context.Context, id string) (*api.WorkflowRun, error) {
	if f.cancelErr != nil {
		return nil, f.cancelErr
	}
	f.runs[id].Status = api.WorkflowRunCancelled
	return f.runs[id], nil
}

func (f *taskRuns) AwaitWorkflowRun(_ context.Context, id string) (*api.WorkflowRun, error) {
	return f.runs[id], nil
}

func (f *taskRuns) ListWorkflowRuns(_ context.Context, req *api.ListWorkflowRunsRequest) (*api.ListWorkflowRunsResponse, error) {
	f.listed = req
	resp := &api.ListWorkflowRunsResponse{NextCursor: "next"}
	for _, run := range f.runs {
		resp.Runs = append(resp.Runs, run.WorkflowRunSummary)
	}
	return resp, nil
}

var taskT0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func withTaskRuns(t *testing.T, runs ...*api.WorkflowRun) *taskRuns {
	t.Helper()
	f := &taskRuns{runs: map[string]*api.WorkflowRun{}}
	for _, run := range runs {
		f.runs[run.RunID] = run
	}
	previous := api.GetWorkflow()
	api.RegisterWorkflow(f)
	t.Cleanup(func() { api.RegisterWorkflow(previous) })
	return f
}

// post sends a JSON-RPC request through the tasks handler in front of next.
func post(t *testing.T, next http.Handler, body string) map[string]interface{} {
	t.Helper()
	rec := httptest.NewRecorder()
	(&workflowTaskHandler{next: next}).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)))
	var answer map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer), rec.Body.String())
	return answer
}

// passThrough is mcp-go's place: it answers every request with "next".
var passThrough = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"by":"next"}}`)
})

func TestTasksOfRunsAreServedFromTheRunStore(t *testing.T) {
	ended := taskT0.Add(time.Minute)
	f := withTaskRuns(t,
		&api.WorkflowRun{
			WorkflowRunSummary: api.WorkflowRunSummary{RunID: "run-1", Status: api.WorkflowRunWaiting, CreatedAt: taskT0},
			Waiting:            &api.WorkflowRunWait{For: "signal go"},
		},
		&api.WorkflowRun{
			WorkflowRunSummary: api.WorkflowRunSummary{RunID: "run-2", Status: api.WorkflowRunCompleted, CreatedAt: taskT0, EndedAt: &ended},
			Result:             map[string]interface{}{"by": "ana"},
		},
	)

	got := post(t, passThrough, `{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"taskId":"run-1"}}`)
	result := got["result"].(map[string]interface{})
	assert.Equal(t, "working", result["status"])
	assert.Equal(t, "waiting for signal go", result["statusMessage"])
	assert.Equal(t, float64(5000), result["pollInterval"])

	got = post(t, passThrough, `{"jsonrpc":"2.0","id":1,"method":"tasks/result","params":{"taskId":"run-2"}}`)
	result = got["result"].(map[string]interface{})
	assert.Nil(t, result["isError"])
	content := result["content"].([]interface{})[0].(map[string]interface{})
	assert.JSONEq(t, `{"by":"ana","run_id":"run-2"}`, content["text"].(string), "what the call would have returned")

	got = post(t, passThrough, `{"jsonrpc":"2.0","id":1,"method":"tasks/list","params":{}}`)
	assert.Len(t, got["result"].(map[string]interface{})["tasks"], 2)
	assert.Equal(t, "next", got["result"].(map[string]interface{})["nextCursor"])
	assert.True(t, f.listed.Mine, "tasks/list lists the caller's runs")

	got = post(t, passThrough, `{"jsonrpc":"2.0","id":1,"method":"tasks/cancel","params":{"taskId":"run-1"}}`)
	assert.Equal(t, "cancelled", got["result"].(map[string]interface{})["status"])
	f.cancelErr = errors.New("workflow run run-1 already ended")
	got = post(t, passThrough, `{"jsonrpc":"2.0","id":1,"method":"tasks/cancel","params":{"taskId":"run-1"}}`)
	assert.Contains(t, got["error"].(map[string]interface{})["message"], "Cannot cancel task")

	got = post(t, passThrough, `{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"taskId":"elsewhere"}}`)
	assert.Equal(t, "next", got["result"].(map[string]interface{})["by"], "a task that is no run is mcp-go's")
}

func TestFailedRunAnswersItsTaskResultAsAnError(t *testing.T) {
	withTaskRuns(t, &api.WorkflowRun{WorkflowRunSummary: api.WorkflowRunSummary{
		RunID: "run-3", Status: api.WorkflowRunFailed, Error: "boom", CreatedAt: taskT0,
	}})
	got := post(t, passThrough, `{"jsonrpc":"2.0","id":1,"method":"tasks/result","params":{"taskId":"run-3"}}`)
	result := got["result"].(map[string]interface{})
	assert.Equal(t, true, result["isError"])
	assert.Contains(t, result["content"].([]interface{})[0].(map[string]interface{})["text"], "boom")
	got = post(t, passThrough, `{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"taskId":"run-3"}}`)
	assert.Equal(t, "failed", got["result"].(map[string]interface{})["status"])
}

// startsRun is mcp-go's place for a call of a workflow tool: it starts the
// run the call's task names and answers as the call would, on a stream when
// stream is set.
func startsRun(t *testing.T, stream bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		assert.NotContains(t, string(body), `"task"`, "mcp-go sees a plain call")
		task := api.WorkflowTaskFrom(r.Context())
		require.NotNil(t, task)
		require.True(t, task.Claim())
		task.Started("run-9", taskT0)
		answer := `{"jsonrpc":"2.0","id":7,"result":{"content":[{"type":"text","text":"{\"run_id\":\"run-9\"}"}]}}`
		if !stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, answer)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "event: message\ndata: "+answer+"\n\n")
	})
}

func TestTaskAugmentedCallOfAWorkflowIsAnsweredWithItsRun(t *testing.T) {
	call := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"call_tool","arguments":{"name":"workflow_deploy","arguments":{}},"task":{"ttl":60000}}}`
	got := post(t, startsRun(t, false), call)
	task := got["result"].(map[string]interface{})["task"].(map[string]interface{})
	assert.Equal(t, "run-9", task["taskId"])
	assert.Equal(t, "working", task["status"])
	assert.Equal(t, taskT0.Format(time.RFC3339Nano), task["createdAt"])

	rec := httptest.NewRecorder()
	(&workflowTaskHandler{next: startsRun(t, true)}).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(call)))
	events := strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n")
	require.Len(t, events, 2)
	assert.Contains(t, events[0], "notifications/progress", "what comes before the answer goes through")
	assert.Contains(t, events[1], `"taskId":"run-9"`, "the answer on a stream is the task")
}

func TestOtherCallsGoOnAsTheyCame(t *testing.T) {
	seen := ""
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = string(body)
		assert.Nil(t, api.WorkflowTaskFrom(r.Context()))
		passThrough(w, r)
	})
	post(t, next, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call_tool","arguments":{"name":"x_kubernetes_list"},"task":{}}}`)
	assert.NotContains(t, seen, `"task"`, "a task for another tool is a plain call")
	post(t, next, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call_tool","arguments":{"name":"workflow_run_list"},"task":{}}}`)
	plain := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	post(t, next, plain)
	assert.Equal(t, plain, seen, "a request that is no task's is not touched")
}
