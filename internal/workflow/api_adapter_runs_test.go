package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/api"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// runsAdapter is an adapter with the workflow "two" of two steps, whose
// second step fails while fail is set.
func runsAdapter(t *testing.T) (*Adapter, *bool) {
	t.Helper()
	fail := new(bool)
	caller := &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_write" && *fail {
			return nil, errors.New("backend down")
		}
		return nil, nil
	}}
	cl := &listingClient{workflows: []musterv1alpha1.Workflow{{
		ObjectMeta: metav1.ObjectMeta{Name: "two"},
		Spec: musterv1alpha1.WorkflowSpec{Steps: []musterv1alpha1.WorkflowStep{
			{ID: "first", Tool: "x_read"}, {ID: "second", Tool: "x_write"},
		}},
	}}}
	return NewAdapterWithClient(cl, "muster", caller, nil, ""), fail
}

// call runs a tool of the adapter and returns its result and its first
// content decoded, when it is JSON.
func call(t *testing.T, a *Adapter, tool string, args map[string]interface{}) (*api.CallToolResult, map[string]interface{}) {
	t.Helper()
	res, err := a.ExecuteTool(context.Background(), tool, args)
	require.NoError(t, err)
	require.NotEmpty(t, res.Content)
	var body map[string]interface{}
	switch c := res.Content[0].(type) {
	case string:
		_ = json.Unmarshal([]byte(c), &body)
	default:
		raw, err := json.Marshal(c)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &body))
	}
	return res, body
}

func TestAdapterRunsAWorkflowAndKeepsItsRun(t *testing.T) {
	a, _ := runsAdapter(t)
	res, body := call(t, a, "action_two", map[string]interface{}{})
	require.False(t, res.IsError)
	runID, _ := body[api.FieldRunID].(string)
	require.NotEmpty(t, runID, "the response names its run")

	_, listed := call(t, a, "workflow_run_list", map[string]interface{}{"workflow_name": "two", "status": "completed"})
	runs, _ := listed["runs"].([]interface{})
	require.Len(t, runs, 1)
	assert.Equal(t, runID, runs[0].(map[string]interface{})[api.FieldRunID])

	_, got := call(t, a, "workflow_run_get", map[string]interface{}{api.FieldRunID: runID})
	assert.Equal(t, "completed", got[api.FieldStatus])
	assert.Len(t, got[api.FieldSteps], 2)

	_, summary := call(t, a, "workflow_run_get", map[string]interface{}{api.FieldRunID: runID, "include_steps": false})
	assert.NotContains(t, summary, api.FieldSteps)
}

func TestAdapterRetriesAFailedRun(t *testing.T) {
	a, fail := runsAdapter(t)
	*fail = true
	res, body := call(t, a, "action_two", map[string]interface{}{})
	require.True(t, res.IsError)
	runID, _ := body[api.FieldRunID].(string)
	require.NotEmpty(t, runID, "a failed run's response names it too")

	_, got := call(t, a, "workflow_run_get", map[string]interface{}{api.FieldRunID: runID})
	assert.Equal(t, "failed", got[api.FieldStatus])

	res, retried := call(t, a, "workflow_run_retry", map[string]interface{}{api.FieldRunID: runID})
	require.False(t, res.IsError)
	assert.Equal(t, "queued", retried[api.FieldStatus])

	res, cancelled := call(t, a, "workflow_run_cancel", map[string]interface{}{api.FieldRunID: runID})
	require.False(t, res.IsError)
	assert.Equal(t, "cancelled", cancelled[api.FieldStatus], "a queued run ends at once")
}

func TestAdapterRunToolsRefuseBadArguments(t *testing.T) {
	a, _ := runsAdapter(t)
	for _, tc := range []struct {
		tool string
		args map[string]interface{}
		want string
	}{
		{"workflow_run_list", map[string]interface{}{"status": "inprogress"}, "status must be one of the enum values"},
		{"workflow_run_list", map[string]interface{}{"status": ""}, "status must be one of the enum values"},
		{"workflow_run_list", map[string]interface{}{"status": 3}, "status must be a string"},
		{"workflow_run_list", map[string]interface{}{"limit": 0}, "limit must be at least 1"},
		{"workflow_run_list", map[string]interface{}{"limit": 1001}, "limit must be at most 1000"},
		{"workflow_run_list", map[string]interface{}{"limit": "ten"}, "limit must be a number"},
		{"workflow_run_list", map[string]interface{}{"cursor": "%%%"}, "invalid cursor"},
		{"workflow_run_get", map[string]interface{}{}, "run_id is required"},
		{"workflow_run_get", map[string]interface{}{api.FieldRunID: "r", "include_steps": "yes"}, "include_steps must be a boolean"},
		{"workflow_run_get", map[string]interface{}{api.FieldRunID: "r", "step_id": nil}, "step_id cannot be null"},
		{"workflow_run_get", map[string]interface{}{api.FieldRunID: "r", "step_id": ""}, "step_id is invalid: cannot be empty"},
		{"workflow_run_get", map[string]interface{}{api.FieldRunID: "nope"}, "workflow run nope not found"},
		{"workflow_run_cancel", map[string]interface{}{}, "run_id is required"},
		{"workflow_run_cancel", map[string]interface{}{api.FieldRunID: "nope"}, "not found"},
		{"workflow_run_retry", map[string]interface{}{api.FieldRunID: ""}, "run_id is required"},
		{"workflow_run_retry", map[string]interface{}{api.FieldRunID: "nope"}, "not found"},
	} {
		res, err := a.ExecuteTool(context.Background(), tc.tool, tc.args)
		require.NoError(t, err, tc.tool)
		require.True(t, res.IsError, "%s %v", tc.tool, tc.args)
		assert.Contains(t, res.Content[0], tc.want, "%s %v", tc.tool, tc.args)
	}

	res, err := a.ExecuteTool(context.Background(), "workflow_run_list", map[string]interface{}{"workflow_name": "", "limit": 5.0})
	require.NoError(t, err)
	assert.False(t, res.IsError, "an empty filter filters nothing")
}

func TestAdapterReportsAWorkflowItCannotFind(t *testing.T) {
	a, _ := runsAdapter(t)
	res, err := a.ExecuteWorkflow(context.Background(), "missing", nil)
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Equal(t, []interface{}{"workflow missing not found"}, res.Content)
}

func TestWithRunIDNamesTheRunBesideAResponseThatIsNoObject(t *testing.T) {
	res := withRunID(mcp.NewToolResultText("plain text"), "run-1", false)
	require.Len(t, res.Content, 2)
	assert.Equal(t, `{"run_id":"run-1"}`, res.Content[1].(mcp.TextContent).Text)

	res = withRunID(mcp.NewToolResultText(`{"a":1}`), "run-2", false)
	require.Len(t, res.Content, 1)
	assert.JSONEq(t, `{"a":1,"run_id":"run-2"}`, res.Content[0].(mcp.TextContent).Text)

	res = withRunID(mcp.NewToolResultText(`{"a":1}`), "run-3", true)
	assert.JSONEq(t, `{"a":1,"run_id":"run-3","dry_run":true}`, res.Content[0].(mcp.TextContent).Text, "a dry run's response says so")
}

func TestRunToolsMetadata(t *testing.T) {
	byName := map[string]api.ToolMetadata{}
	for _, tool := range runToolsMetadata() {
		byName[tool.Name] = tool
	}
	require.Len(t, byName, 5)
	for _, name := range []string{"workflow_run_list", "workflow_run_get"} {
		require.NotNil(t, byName[name].Annotations)
		assert.True(t, *byName[name].Annotations.ReadOnlyHint, name)
	}
	for _, name := range []string{"workflow_run_cancel", "workflow_run_retry", "workflow_run_signal"} {
		assert.False(t, *byName[name].Annotations.ReadOnlyHint, name)
		_, nested := nestedWorkflowName(name)
		assert.False(t, nested, "%s is a management tool, not a workflow", name)
	}
}
