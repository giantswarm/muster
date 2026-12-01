package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// withWorkflows makes d's workflow steps find the given workflows.
func withWorkflows(d *driver, workflows ...*api.Workflow) {
	d.cfg.lookup = func(_ context.Context, _, name string) (*api.Workflow, error) {
		for _, wf := range workflows {
			if wf.Name == name {
				return wf, nil
			}
		}
		return nil, api.NewWorkflowNotFoundError(name)
	}
}

// childOf is a workflow whose step calls x_child with its input's value.
func childOf() *api.Workflow {
	return &api.Workflow{
		Name:   "child",
		Args:   map[string]api.ArgDefinition{"value": {Type: "string", Required: true}},
		Steps:  []api.WorkflowStep{{ID: "work", Tool: "x_child", Args: map[string]interface{}{"value": "{{ .input.value }}"}}},
		Output: map[string]interface{}{"echo": "{{ .input.value }}"},
	}
}

// parentOf is a workflow that starts child with value and returns what the
// child returned.
func parentOf(allowFailure bool) *api.Workflow {
	return &api.Workflow{
		Name: "parent",
		Steps: []api.WorkflowStep{{
			ID: "child", Workflow: "child", Subject: "item-{{ .input.item }}", AllowFailure: allowFailure,
			Args: map[string]interface{}{"value": "v-{{ .input.item }}"},
		}},
		Args:   map[string]api.ArgDefinition{"item": {Type: "string"}},
		Output: map[string]interface{}{"child": "{{ .results.child.status }}"},
	}
}

func TestWorkflowStepWaitsForItsChildRun(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := &recordingCaller{}
	d := testReplica(t, store, clk, caller, nil)
	withWorkflows(d, childOf())

	run, end := d.start(context.Background(), parentOf(false), map[string]interface{}{"item": "7"})
	require.NotNil(t, end.suspended, "the parent waits for the child a worker runs")
	assert.Nil(t, keptRun(t, store, run.ID).WakeAt, "only the child's end wakes the parent")
	childID := end.suspended.wait.ChildRunID
	child := keptRun(t, store, childID)
	assert.Equal(t, runstore.StatusQueued, child.Status)
	assert.Equal(t, run.ID, child.ParentID)
	assert.Equal(t, "item-7", child.Subject)
	assert.JSONEq(t, `{"value":"v-7"}`, string(child.Input))

	settle(t, d)
	assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, childID).Status)
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCompleted, kept.Status, "the child's end woke the parent")
	assert.JSONEq(t, `{"child":"completed"}`, string(kept.Result))
	result := stepResult(t, store, run.ID, 1)
	assert.Equal(t, map[string]interface{}{"echo": "v-7"}, result["output"])
	assert.Equal(t, childID, result["runId"])
	assert.Equal(t, []string{"x_child@" + childID + "/work/1"}, caller.keys())
}

func TestFailedChildFailsItsStepUnlessItMayFail(t *testing.T) {
	for _, allowFailure := range []bool{false, true} {
		store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
		caller := &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
			if tool == "x_child" {
				return nil, errors.New("boom")
			}
			return nil, nil
		}}
		d := testReplica(t, store, clk, caller, nil)
		withWorkflows(d, childOf())
		run, _ := d.start(context.Background(), parentOf(allowFailure), map[string]interface{}{"item": "1"})
		settle(t, d)
		kept := keptRun(t, store, run.ID)
		if allowFailure {
			assert.Equal(t, runstore.StatusCompleted, kept.Status)
			assert.JSONEq(t, `{"child":"failed"}`, string(kept.Result))
			continue
		}
		assert.Equal(t, runstore.StatusFailed, kept.Status)
		assert.Contains(t, kept.Error, "of workflow child failed")
	}
}

func TestChildRunsNestAtMostEightDeep(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	self := &api.Workflow{Name: "self", Steps: []api.WorkflowStep{{ID: "again", Workflow: "self"}}}
	withWorkflows(d, self)

	run, _ := d.start(context.Background(), self, nil)
	settle(t, d)
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusFailed, kept.Status)
	page, err := store.List(context.Background(), runstore.ListOptions{Namespaces: []string{"muster"}, Workflow: "self"})
	require.NoError(t, err)
	assert.Len(t, page.Runs, api.MaxChildDepth+1)
	deepest := page.Runs[0]
	assert.Contains(t, deepest.Error, "child runs nest at most 8 deep")
}

func TestCancelCancelsTheOpenChildrenAndRunsOnCancel(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := &recordingCaller{}
	d := testReplica(t, store, clk, caller, nil)
	withWorkflows(d, childOf())
	parent := parentOf(false)
	parent.OnCancel = []api.WorkflowSubStep{{ID: "unclaim", Tool: "x_unclaim"}}

	run, end := d.start(context.Background(), parent, map[string]interface{}{"item": "2"})
	childID := end.suspended.wait.ChildRunID

	cancelled, err := d.cancel(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.WorkflowRunWaiting, cancelled.Status, "a run with onCancel steps ends once they ran")
	assert.True(t, cancelled.CancelRequested)
	assert.Equal(t, runstore.StatusCancelled, keptRun(t, store, childID).Status, "its open child is cancelled")

	settle(t, d)
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCancelled, kept.Status)
	assert.Equal(t, []string{"x_unclaim@" + run.ID + "/onCancel.unclaim/1"}, caller.keys(), "onCancel runs as the starter; the child ran nothing")
	assert.Equal(t, []runstore.EventType{runstore.EventStarted, runstore.EventWaiting, runstore.EventCancelled},
		eventTypes(t, store, run.ID))
}

func TestCancelWhenCancelsAWaitingRunWhenItHolds(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	closed := false
	caller := answering("x_issue", func() string {
		if closed {
			return `{"closed": true}`
		}
		return `{"closed": false}`
	})
	d := testReplica(t, store, clk, caller, nil)
	wf := &api.Workflow{
		Name: "guarded",
		CancelWhen: &api.WorkflowCancelWhen{
			Steps: []api.WorkflowSubStep{{ID: "issue", Tool: "x_issue"}},
			Until: "{{ .results.issue.closed }}", Every: "10m",
		},
		OnCancel: []api.WorkflowSubStep{{ID: "cleanup", Tool: "x_cleanup"}},
		Steps:    []api.WorkflowStep{{ID: "approval", Wait: &api.WorkflowWait{Signal: "approve", Timeout: "24h"}}},
	}
	run, end := d.start(context.Background(), wf, nil)
	require.NotNil(t, end.suspended)
	assert.Equal(t, driverT0.Add(10*time.Minute), *keptRun(t, store, run.ID).WakeAt, "cancelWhen's interval bounds the wait")

	closed = true
	clk.Step(10 * time.Minute)
	settle(t, d)
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCancelled, kept.Status)
	assert.Contains(t, kept.Error, "its cancelWhen held")
	assert.Equal(t, []string{
		"x_issue@" + run.ID + "/cancelWhen.issue_1/1", "x_issue@" + run.ID + "/cancelWhen.issue_2/1",
		"x_cleanup@" + run.ID + "/onCancel.cleanup/1",
	}, caller.keys())
	assert.Equal(t, []string{"issue", "cleanup"}, stepIDs(t, store, run.ID), "the check that cancelled the run is kept")
}

func TestEnqueueKeepsARunWhoseInputDoesNotValidateAsFailed(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	run, err := d.enqueue(context.Background(), enqueueRequest{Workflow: childOf(), Subject: "s"})
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusFailed, run.Status)
	assert.Contains(t, run.Error, "required field 'value' is missing")

	again, err := d.enqueue(context.Background(), enqueueRequest{Workflow: childOf(), ID: run.ID})
	require.NoError(t, err)
	assert.Equal(t, run.ID, again.ID, "a run of the same ID is returned as it is")
}
