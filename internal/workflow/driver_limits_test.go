package workflow

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// limitedWorkflow holds at most two open runs per owner; each run waits
// for its signal "done", then calls x_work.
func limitedWorkflow() *api.Workflow {
	return &api.Workflow{
		Name:        "sdlc",
		Args:        map[string]api.ArgDefinition{"owner": {Type: "string", Default: ""}},
		Concurrency: []api.WorkflowConcurrency{{Key: "{{ .input.owner }}", Max: 2}},
		Steps: []api.WorkflowStep{
			{ID: "review", Wait: &api.WorkflowWait{Signal: "done", Timeout: "24h"}},
			{ID: "work", Tool: "x_work"},
		},
	}
}

func TestConcurrencyHoldsARunUntilAnotherOfItsKeyEnds(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := &recordingCaller{}
	d := testReplica(t, store, clk, caller, nil)
	ctx := context.Background()
	start := func(owner string) (*runstore.Run, runEnd) {
		run, end := d.start(ctx, limitedWorkflow(), map[string]interface{}{"owner": owner})
		require.NotNil(t, run)
		return run, end
	}

	first, end := start("alice")
	require.NotNil(t, end.suspended, "an admitted run runs inline, as any run")
	assert.Equal(t, []runstore.Limit{{Key: "0:alice", Max: 2}}, keptRun(t, store, first.ID).Limits)
	_, end = start("alice")
	require.NotNil(t, end.suspended)
	held, end := start("alice")
	assert.Equal(t, "concurrency alice 2/2", end.queued, "the third run of an owner is held")
	assert.Nil(t, end.suspended)
	bob, end := start("bob")
	assert.NotNil(t, end.suspended, "another owner's run is not held")
	_, end = start("")
	assert.NotNil(t, end.suspended, "an empty key does not limit")

	kept := keptRun(t, store, held.ID)
	assert.Equal(t, runstore.StatusQueued, kept.Status)
	assert.Equal(t, []runstore.EventType{runstore.EventHeld}, eventTypes(t, store, held.ID))
	got, err := d.get(ctx, &api.GetWorkflowRunRequest{RunID: held.ID})
	require.NoError(t, err)
	require.NotNil(t, got.Waiting)
	assert.Equal(t, "concurrency alice 2/2", got.Waiting.For, "the run says what it waits for")
	settle(t, d)
	assert.Equal(t, runstore.StatusQueued, keptRun(t, store, held.ID).Status, "no worker claims a held run")

	_, err = d.signal(ctx, &api.SignalWorkflowRunRequest{RunID: bob.ID, Name: "done"})
	require.NoError(t, err)
	settle(t, d)
	assert.Equal(t, runstore.StatusQueued, keptRun(t, store, held.ID).Status, "another key's end makes no room")

	_, err = d.signal(ctx, &api.SignalWorkflowRunRequest{RunID: first.ID, Name: "done"})
	require.NoError(t, err)
	settle(t, d)
	assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, first.ID).Status)
	admitted := keptRun(t, store, held.ID)
	assert.Equal(t, runstore.StatusWaiting, admitted.Status, "the held run is admitted when one of its key ends, and runs")
	assert.Empty(t, admitted.Held)
	assert.Equal(t, []runstore.EventType{runstore.EventHeld, runstore.EventStarted, runstore.EventWaiting}, eventTypes(t, store, held.ID))
}

func TestConcurrencyKeyThatDoesNotRenderFailsTheRun(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	wf := limitedWorkflow()
	wf.Concurrency = []api.WorkflowConcurrency{{Key: "{{ .input.repo }}", Max: 1}}
	run, end := d.start(context.Background(), wf, nil)
	require.NotNil(t, run)
	assert.True(t, end.failed)
	assert.Contains(t, end.failure, "concurrency[0] key")
	assert.Equal(t, runstore.StatusFailed, keptRun(t, store, run.ID).Status)
}

func TestHeldCallAnswersQueued(t *testing.T) {
	var answer map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(queuedAnswer(&runstore.Run{ID: "r1"}, "concurrency alice 2/2")), &answer))
	assert.Equal(t, map[string]interface{}{"run_id": "r1", "status": "queued", "waiting": map[string]interface{}{"for": "concurrency alice 2/2"}}, answer)
}

func TestHeldTaskIsQueued(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		_, end := d.start(ctx, limitedWorkflow(), map[string]interface{}{"owner": "alice"})
		require.NotNil(t, end.suspended)
	}
	run, end := d.startDetached(ctx, limitedWorkflow(), map[string]interface{}{"owner": "alice"})
	require.NotNil(t, run)
	assert.Equal(t, "concurrency alice 2/2", end.queued, "a task's run is held as a call's is")
}

func TestCancellingAHeldRunEndsItAtOnce(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	ctx := context.Background()
	wf := limitedWorkflow()
	wf.OnCancel = []api.WorkflowSubStep{{ID: "unclaim", Tool: "x_unclaim"}}
	for i := 0; i < 2; i++ {
		_, end := d.start(ctx, wf, map[string]interface{}{"owner": "alice"})
		require.NotNil(t, end.suspended)
	}
	held, end := d.start(ctx, wf, map[string]interface{}{"owner": "alice"})
	require.NotEmpty(t, end.queued)
	cancelled, err := d.cancel(ctx, held.ID)
	require.NoError(t, err)
	assert.Equal(t, api.WorkflowRunCancelled, cancelled.Status, "a held run ran nothing to clean up")
	assert.Empty(t, keptRun(t, store, held.ID).Held)
}
