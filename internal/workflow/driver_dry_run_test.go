package workflow

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// dryReplica is a replica whose starters see x_read and x_note as
// read-only tools and every other tool as a write.
func dryReplica(t *testing.T, store runstore.Store, caller ToolCaller) *driver {
	t.Helper()
	d := testReplica(t, store, testingclock.NewFakeClock(driverT0), caller, nil)
	yes := true
	d.cfg.executor.listTools = func(context.Context) []mcp.Tool {
		return []mcp.Tool{
			{Name: "x_read", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &yes}},
			{Name: "x_note", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &yes}},
		}
	}
	return d
}

// openPR reads, opens a pull request -- a write, answered when answer is
// set -- and notes the pull request's number.
func openPR(answer interface{}) *api.Workflow {
	return &api.Workflow{
		Name: "open-pr",
		Args: map[string]api.ArgDefinition{"repo": {Type: "string", Default: "org/repo"}},
		Steps: []api.WorkflowStep{
			{ID: "read", Tool: "x_read", Args: map[string]interface{}{"repo": "{{ .input.repo }}"}},
			{ID: "open", Tool: "x_open_pr", Args: map[string]interface{}{"repo": "{{ .input.repo }}", "title": "fix"}, DryRun: answer},
			{ID: "note", Tool: "x_note", Args: map[string]interface{}{"pr": "{{ .results.open.number }}"}},
		},
		OnFailure: []api.WorkflowSubStep{{ID: "cleanup", Tool: "x_cleanup"}},
	}
}

// keptSteps are a run's step rows.
func keptSteps(t *testing.T, store runstore.Store, id string) []runstore.Step {
	t.Helper()
	steps, err := store.Steps(context.Background(), id)
	require.NoError(t, err)
	return steps
}

func heldOfRow(t *testing.T, step runstore.Step) api.WorkflowRunHeldWrite {
	t.Helper()
	require.NotNil(t, step.Held, "step %s was held", step.StepID)
	var held api.WorkflowRunHeldWrite
	require.NoError(t, json.Unmarshal(step.Held, &held))
	return held
}

func TestADryRunReadsForRealAndHoldsItsWritesWithTheirAnswers(t *testing.T) {
	store, caller := runstore.NewMemory(), &recordingCaller{}
	d := dryReplica(t, store, caller)
	wf := openPR(map[string]interface{}{"number": 42, "url": "https://example.com/{{ .input.repo }}/pull/42"})
	wf.DryRun = true

	run, end := d.start(context.Background(), wf, nil)
	require.NoError(t, end.err)
	assert.True(t, run.DryRun)
	assert.Equal(t, []string{"x_read@" + run.ID + "/read/1", "x_note@" + run.ID + "/note/1"}, caller.keys(), "the write is not made")
	assert.Equal(t, float64(42), caller.calls[1].args["pr"], "a later step sees the answer as the step's result")

	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCompleted, kept.Status)
	assert.True(t, kept.DryRun)
	steps := keptSteps(t, store, run.ID)
	require.Len(t, steps, 3)
	open := steps[1]
	assert.Equal(t, statusHeld, open.Status)
	assert.JSONEq(t, `{"repo":"org/repo","title":"fix"}`, string(open.Input), "what the call would have carried")
	assert.JSONEq(t, `{"number":42,"url":"https://example.com/org/repo/pull/42"}`, string(open.Result), "the rendered answer")
	assert.Equal(t, api.WorkflowRunHeldWrite{IdempotencyKey: run.ID + "/open/1", DestructiveHint: true, Position: 1, Answered: true}, heldOfRow(t, open))
	assert.Nil(t, steps[0].Held, "a read is not held")

	got, err := d.get(context.Background(), &api.GetWorkflowRunRequest{RunID: run.ID, IncludeSteps: true})
	require.NoError(t, err)
	assert.True(t, got.DryRun)
	assert.Equal(t, 1, got.HeldWrites)
	require.NotNil(t, got.Steps[1].Held)
	assert.True(t, got.Steps[1].Held.Answered)
	summary, err := d.get(context.Background(), &api.GetWorkflowRunRequest{RunID: run.ID, IncludeSteps: false})
	require.NoError(t, err)
	assert.Equal(t, 1, summary.HeldWrites, "counted without the steps too")
	assert.Empty(t, summary.Steps)

	yes := true
	listed, err := d.list(context.Background(), &api.ListWorkflowRunsRequest{DryRun: &yes})
	require.NoError(t, err)
	require.Len(t, listed.Runs, 1)
	assert.True(t, listed.Runs[0].DryRun)
}

func TestADryRunStopsAtAWriteWithoutAnAnswer(t *testing.T) {
	store, caller := runstore.NewMemory(), &recordingCaller{}
	d := dryReplica(t, store, caller)
	wf := openPR(nil)
	wf.DryRun = true

	run, end := d.start(context.Background(), wf, nil)
	require.NoError(t, end.err)
	assert.False(t, end.failed, "a stop is no failure")
	assert.Equal(t, []string{"x_read@" + run.ID + "/read/1"}, caller.keys(), "neither the write nor the steps after it, nor onFailure, run")

	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCompleted, kept.Status)
	var result map[string]interface{}
	require.NoError(t, json.Unmarshal(kept.Result, &result))
	assert.Equal(t, "open", result[dryRunStoppedField])
	assert.Equal(t, "dry run stopped at open: a write without a dry-run answer", result[api.FieldMessage])
	assert.Equal(t, "open", stoppedAt(kept))
	assert.Equal(t, []string{"read", "open"}, stepIDs(t, store, run.ID))
	held := heldOfRow(t, keptSteps(t, store, run.ID)[1])
	assert.False(t, held.Answered)
}

func TestADryRunArgumentMakesOneRunOfALiveWorkflowDry(t *testing.T) {
	store, caller := runstore.NewMemory(), answering("x_open_pr", func() string { return `{"number": 9}` })
	d := dryReplica(t, store, caller)
	wf := openPR(map[string]interface{}{"number": 7})

	dry, end := d.start(context.Background(), wf, map[string]interface{}{api.DryRunArgKey: true})
	require.NoError(t, end.err)
	assert.True(t, keptRun(t, store, dry.ID).DryRun)
	assert.JSONEq(t, `{"repo":"org/repo"}`, string(keptRun(t, store, dry.ID).Input), "the reserved argument is no input")
	assert.NotContains(t, caller.keys(), "x_open_pr@"+dry.ID+"/open/1")

	live, end := d.start(context.Background(), wf, nil)
	require.NoError(t, end.err)
	assert.False(t, keptRun(t, store, live.ID).DryRun)
	assert.Contains(t, caller.keys(), "x_open_pr@"+live.ID+"/open/1", "a live run writes")

	wf.DryRun = true
	stillDry, end := d.start(context.Background(), wf, map[string]interface{}{api.DryRunArgKey: false})
	require.NoError(t, end.err)
	assert.True(t, keptRun(t, store, stillDry.ID).DryRun, "no argument makes a dry workflow's run live")
}

func TestAChildOfADryRunIsDryAndItsStopStopsTheParent(t *testing.T) {
	store, caller := runstore.NewMemory(), &recordingCaller{}
	d := dryReplica(t, store, caller)
	withWorkflows(d, childOf())
	parent := parentOf(false)
	parent.DryRun = true

	run, end := d.start(context.Background(), parent, map[string]interface{}{"item": "7"})
	require.NotNil(t, end.suspended)
	childID := end.suspended.wait.ChildRunID
	assert.True(t, keptRun(t, store, childID).DryRun, "a child of a dry run is dry")

	settle(t, d)
	child := keptRun(t, store, childID)
	assert.Equal(t, runstore.StatusCompleted, child.Status)
	assert.Equal(t, "work", stoppedAt(child), "x_child is a write without an answer")
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCompleted, kept.Status)
	assert.Equal(t, "child", stoppedAt(kept), "the parent ends the same way")
	var result map[string]interface{}
	require.NoError(t, json.Unmarshal(kept.Result, &result))
	assert.Equal(t, "dry run stopped at child: its child run "+childID+" of workflow child stopped at work", result[api.FieldMessage])
	assert.Empty(t, caller.keys(), "nothing was written")
}

func TestARunStartedByADryRunsCallIsDry(t *testing.T) {
	store := runstore.NewMemory()
	d := dryReplica(t, store, &recordingCaller{})
	parent := &runState{RunID: "6f0c3c1e-0000-4000-8000-000000000001", DryRun: true}
	run, end := d.start(withRunCalls(context.Background(), parent), &api.Workflow{Name: "called", Steps: []api.WorkflowStep{{ID: "r", Tool: "x_read"}}}, nil)
	require.NoError(t, end.err)
	assert.Equal(t, parent.RunID, run.ParentID)
	assert.True(t, keptRun(t, store, run.ID).DryRun, "a workflow_<name> call of a dry run starts a dry child")
}

func TestADryRunHoldsEachCallOfAForEach(t *testing.T) {
	store, caller := runstore.NewMemory(), &recordingCaller{}
	d := dryReplica(t, store, caller)
	wf := &api.Workflow{
		Name: "fan", DryRun: true,
		Args: map[string]api.ArgDefinition{"items": {Type: "array", Required: true}},
		Steps: []api.WorkflowStep{
			{ID: "each", ForEach: &api.WorkflowForEach{Items: "{{ .input.items }}", Parallelism: 2, Steps: []api.WorkflowSubStep{
				{ID: "put", Tool: "x_put", Args: map[string]interface{}{"name": "{{ .vars.item }}"}, DryRun: map[string]interface{}{"put": "{{ .vars.item }}"}},
			}}},
			{ID: "note", Tool: "x_note", Args: map[string]interface{}{"last": "{{ .results.put.put }}"}},
		},
	}
	run, end := d.start(context.Background(), wf, map[string]interface{}{"items": []interface{}{"a", "b", "c"}})
	require.NoError(t, end.err)
	steps := keptSteps(t, store, run.ID)
	require.Len(t, steps, 4)
	for i, name := range []string{"a", "b", "c"} {
		assert.Equal(t, statusHeld, steps[i].Status)
		assert.JSONEq(t, `{"name":"`+name+`"}`, string(steps[i].Input))
		assert.JSONEq(t, `{"put":"`+name+`"}`, string(steps[i].Result))
		held := heldOfRow(t, steps[i])
		assert.Equal(t, run.ID+"/put_"+strconv.Itoa(i)+"/1", held.IdempotencyKey)
		assert.Equal(t, 0, held.Position)
	}
	assert.Equal(t, []string{"x_note@" + run.ID + "/note/1"}, caller.keys())
	assert.Equal(t, "c", caller.calls[0].args["last"])
}

func TestADryRunStopsAtAForEachCallWithoutAnAnswerWhateverAllowFailureSays(t *testing.T) {
	store, caller := runstore.NewMemory(), &recordingCaller{}
	d := dryReplica(t, store, caller)
	wf := &api.Workflow{
		Name: "fan", DryRun: true,
		Args: map[string]api.ArgDefinition{"items": {Type: "array", Required: true}},
		Steps: []api.WorkflowStep{
			{ID: "each", AllowFailure: true, ForEach: &api.WorkflowForEach{Items: "{{ .input.items }}", Steps: []api.WorkflowSubStep{
				{ID: "put", Tool: "x_put", AllowFailure: true},
			}}},
			{ID: "note", Tool: "x_note"},
		},
	}
	run, end := d.start(context.Background(), wf, map[string]interface{}{"items": []interface{}{"a", "b"}})
	require.NoError(t, end.err)
	assert.Equal(t, "put", stoppedAt(keptRun(t, store, run.ID)), "the step that held the write")
	assert.Equal(t, []string{"put"}, stepIDs(t, store, run.ID), "the loop stops at its first held call")
	assert.Empty(t, caller.keys())
}

func TestADryRunHoldsTheWritesOfItsCleanupAndOfConditions(t *testing.T) {
	store, caller := runstore.NewMemory(), &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_read" {
			return mcp.NewToolResultError("not found"), nil
		}
		return nil, nil
	}}
	d := dryReplica(t, store, caller)
	wf := &api.Workflow{
		Name: "cleanup", DryRun: true,
		Steps: []api.WorkflowStep{{ID: "read", Tool: "x_read"}},
		OnFailure: []api.WorkflowSubStep{
			{ID: "undo", Tool: "x_undo"},
			{ID: "tell", Tool: "x_note"},
		},
	}
	run, end := d.start(context.Background(), wf, nil)
	assert.True(t, end.failed, "a read that fails fails a dry run as a live one")
	assert.Equal(t, []string{"read", "undo", "tell"}, stepIDs(t, store, run.ID), "a held cleanup write without an answer does not stop the cleanup")
	assert.Equal(t, statusHeld, keptSteps(t, store, run.ID)[1].Status)
	assert.Equal(t, run.ID+"/onFailure.undo/1", heldOfRow(t, keptSteps(t, store, run.ID)[1]).IdempotencyKey)
	assert.Equal(t, []string{"x_read@" + run.ID + "/read/1", "x_note@" + run.ID + "/onFailure.tell/1"}, caller.keys())

	conditioned := &api.Workflow{Name: "gated", DryRun: true, Steps: []api.WorkflowStep{
		{ID: "gate", Tool: "x_note", Condition: &api.WorkflowCondition{Tool: "x_lock", Expect: api.WorkflowConditionExpectation{Success: true}}},
	}}
	run, end = d.start(context.Background(), conditioned, nil)
	require.NoError(t, end.err)
	assert.Equal(t, "gate", stoppedAt(keptRun(t, store, run.ID)), "a condition's write cannot be answered: the run stops")
	steps := keptSteps(t, store, run.ID)
	require.Len(t, steps, 1)
	assert.Equal(t, "x_lock", steps[0].Tool)
	assert.Equal(t, run.ID+"/gate.condition/1", heldOfRow(t, steps[0]).IdempotencyKey)
}
