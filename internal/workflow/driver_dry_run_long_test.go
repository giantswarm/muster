package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

func TestADryWorkflowGoingLiveSubscribesAfreshAndStartsLiveRuns(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	// Like core_tool_changed with includeExisting: a subscription's first
	// poll answers every item there is.
	poller := &fakePoller{next: func(req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
		cursor, next := "c1", int64(60000)
		if req.Cursor != nil {
			return &api.MCPEventPollResult{Cursor: &cursor, NextPollMs: &next}, nil
		}
		return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{occurrence("e1", "A", "Up Next")}, Cursor: &cursor, NextPollMs: &next}, nil
	}}
	wf := boardWorkflow()
	wf.DryRun = true
	d := subscribedReplica(t, store, clk, poller)
	d.cfg.workflows = func(context.Context) ([]api.Workflow, map[string]error) { return []api.Workflow{wf}, nil }
	ctx := context.Background()
	runsOfA := func() []*runstore.Run {
		page, err := store.List(ctx, runstore.ListOptions{Namespaces: []string{"org-a"}, Subject: "A"})
		require.NoError(t, err)
		return page.Runs
	}

	tick(d)
	require.Len(t, runsOfA(), 1)
	dry := runsOfA()[0]
	assert.True(t, dry.DryRun, "a dry Workflow's subscriptions start dry runs")
	settle(t, d)
	assert.Equal(t, runstore.StatusWaiting, keptRun(t, store, dry.ID).Status)

	wf.DryRun = false
	d.subs.changed()
	tick(d)
	subs, err := store.Subscriptions(ctx)
	require.NoError(t, err)
	assert.Len(t, subs, 2, "going live subscribes afresh")
	require.Len(t, poller.polls, 2)
	assert.Nil(t, poller.polls[1].Cursor, "from a cursor of its own")
	runs := runsOfA()
	require.Len(t, runs, 2, "the item there is starts a live run, though a dry run of it is open")
	for _, r := range runs {
		assert.Equal(t, r.ID == dry.ID, r.DryRun, "the new run is live, the open dry run stays dry")
	}
	assert.Equal(t, runstore.StatusWaiting, keptRun(t, store, dry.ID).Status)
}

func TestADryRunHoldsTheWritesOfParallelGroupsRepeatsWaitsAndCancelWhen(t *testing.T) {
	failingRead := func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_read" {
			return mcp.NewToolResultError("gone"), nil
		}
		return nil, nil
	}
	cases := []struct {
		name    string
		respond func(context.Context, string, map[string]interface{}) (*mcp.CallToolResult, error)
		wf      *api.Workflow
		stopped string
		steps   []string
	}{{
		name:    "a parallel group stops at a held write though another sibling failed and allowFailure holds",
		respond: failingRead,
		wf: &api.Workflow{Name: "fan", DryRun: true, Steps: []api.WorkflowStep{
			{ID: "both", AllowFailure: true, Parallel: []api.WorkflowSubStep{{ID: "read", Tool: "x_read"}, {ID: "write", Tool: "x_write"}}},
			{ID: "after", Tool: "x_note"},
		}},
		stopped: "write", steps: []string{"read", "write"},
	}, {
		name: "a repeat stops at a held write whatever allowFailure says",
		wf: &api.Workflow{Name: "loop", DryRun: true, Steps: []api.WorkflowStep{
			{ID: "loop", AllowFailure: true, Repeat: &api.WorkflowRepeat{Until: "{{ true }}", Max: 2, Steps: []api.WorkflowStep{{ID: "write", Tool: "x_write"}}}},
			{ID: "after", Tool: "x_note"},
		}},
		stopped: "write", steps: []string{"write"},
	}, {
		name: "a wait stops at a read step that writes",
		wf: &api.Workflow{Name: "wait", DryRun: true, Steps: []api.WorkflowStep{
			{ID: "ci", Wait: &api.WorkflowWait{Timeout: "1h", Until: "{{ true }}", Steps: []api.WorkflowSubStep{{ID: "poke", Tool: "x_poke"}}}},
		}},
		stopped: "poke", steps: []string{"poke"},
	}, {
		name: "cancelWhen stops at a read step that writes",
		wf: &api.Workflow{Name: "guarded", DryRun: true,
			CancelWhen: &api.WorkflowCancelWhen{Until: "{{ false }}", Steps: []api.WorkflowSubStep{{ID: "poke", Tool: "x_poke"}}},
			Steps:      []api.WorkflowStep{{ID: "after", Tool: "x_note"}},
		},
		stopped: "poke", steps: []string{"poke"},
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := runstore.NewMemory()
			d := dryReplica(t, store, &recordingCaller{respond: tc.respond})
			run, end := d.start(context.Background(), tc.wf, nil)
			require.NoError(t, end.err)
			kept := keptRun(t, store, run.ID)
			assert.Equal(t, runstore.StatusCompleted, kept.Status)
			assert.Equal(t, tc.stopped, stoppedAt(kept))
			assert.Equal(t, tc.steps, stepIDs(t, store, run.ID))
		})
	}
}

func TestADryRunThatWaitsResumesDryOnAnyReplica(t *testing.T) {
	store, caller := runstore.NewMemory(), &recordingCaller{}
	d := dryReplica(t, store, caller)
	wf := &api.Workflow{Name: "later", DryRun: true, Steps: []api.WorkflowStep{
		{ID: "decide", Wait: &api.WorkflowWait{Signal: "go", Timeout: "1h"}},
		{ID: "write", Tool: "x_write", DryRun: map[string]interface{}{"ok": true}},
	}}
	run, end := d.start(context.Background(), wf, nil)
	require.NotNil(t, end.suspended)
	_, err := d.signal(context.Background(), &api.SignalWorkflowRunRequest{RunID: run.ID, Name: "go"})
	require.NoError(t, err)
	d.cfg.clock.(*testingclock.FakeClock).Step(time.Second)
	settle(t, d)
	assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, run.ID).Status)
	assert.Equal(t, statusHeld, keptSteps(t, store, run.ID)[1].Status, "the resumed run is still dry")
	assert.Empty(t, caller.keys())
}

func TestADryRunRepeatsAStepACrashInterrupted(t *testing.T) {
	store := runstore.NewMemory()
	a := dryReplica(t, deadReplica{store}, &recordingCaller{})
	clk := a.cfg.clock.(*testingclock.FakeClock)
	wf := twoSteps()
	wf.DryRun = true
	run := crashAt(t, a, a.cfg.executor.toolCaller.(*recordingCaller), "x_read", wf)

	callerB := &recordingCaller{}
	b := dryReplica(t, store, callerB)
	b.cfg.clock = clk
	clk.Step(defaultLease + time.Second)
	b.claim(context.Background())
	b.resumes.Wait()
	assert.Equal(t, []string{"x_read@" + run.ID + "/first/1"}, callerB.keys(),
		"a dry run made no write a repeat could make twice, whatever its tools' hints")
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCompleted, kept.Status)
	assert.Equal(t, "second", stoppedAt(kept))
}
