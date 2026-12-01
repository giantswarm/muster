package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// t0 is when the driver tests start.
var driverT0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// keyedCall is a tool call a recordingCaller saw.
type keyedCall struct {
	tool string
	key  string
	args map[string]interface{}
}

// recordingCaller answers every tool with {"ok": true} unless respond says
// otherwise, and records each call with its idempotency key.
type recordingCaller struct {
	mu      sync.Mutex
	calls   []keyedCall
	respond func(ctx context.Context, tool string, args map[string]interface{}) (*mcp.CallToolResult, error)
}

func (c *recordingCaller) CallToolInternal(ctx context.Context, tool string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	key, _ := api.CallerMeta(ctx)[api.IdempotencyKeyRequestMetaKey].(string)
	c.mu.Lock()
	c.calls = append(c.calls, keyedCall{tool: tool, key: key, args: args})
	c.mu.Unlock()
	if c.respond != nil {
		if res, err := c.respond(ctx, tool, args); res != nil || err != nil {
			return res, err
		}
	}
	return mcp.NewToolResultText(`{"ok": true}`), nil
}

func (c *recordingCaller) keys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := make([]string, 0, len(c.calls))
	for _, call := range c.calls {
		keys = append(keys, call.tool+"@"+call.key)
	}
	return keys
}

// testReplica is one replica's driver over a shared store and clock.
func testReplica(t *testing.T, store runstore.Store, clk *testingclock.FakeClock, caller ToolCaller, hints map[string]bool) *driver {
	t.Helper()
	executor := NewWorkflowExecutor(caller, nil)
	executor.now = func() time.Time { return clk.Now().UTC() }
	return newDriver(driverConfig{
		store:     store,
		executor:  executor,
		namespace: "muster",
		clock:     clk,
		toolHints: func(context.Context) map[string]bool { return hints },
		ready:     func() bool { return true },
	})
}

// deadReplica is a replica's view of the store that never renews a lease,
// as a replica that stopped.
type deadReplica struct{ runstore.Store }

func (deadReplica) Renew(context.Context, string, string, time.Time) (bool, error) { return false, nil }

// twoSteps is a workflow of two tool steps and a cleanup step.
func twoSteps() *api.Workflow {
	return &api.Workflow{
		Name: "two-steps",
		Args: map[string]api.ArgDefinition{"env": {Type: "string", Default: "dev"}},
		Steps: []api.WorkflowStep{
			{ID: "first", Tool: "x_read", Args: map[string]interface{}{"env": "{{ .input.env }}"}},
			{ID: "second", Tool: "x_write"},
		},
		OnFailure: []api.WorkflowSubStep{{ID: "cleanup", Tool: "x_cleanup"}},
	}
}

func eventTypes(t *testing.T, store runstore.Store, runID string) []runstore.EventType {
	t.Helper()
	events, err := store.Events(context.Background(), runstore.EventFilter{RunID: runID})
	require.NoError(t, err)
	types := make([]runstore.EventType, 0, len(events))
	for _, e := range events {
		types = append(types, e.Type)
	}
	return types
}

func TestDriverRunsInlineAndKeepsTheRun(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := &recordingCaller{}
	d := testReplica(t, store, clk, caller, nil)

	run, end := d.start(context.Background(), twoSteps(), map[string]interface{}{"env": "prod"})
	require.NoError(t, end.err)
	require.NotNil(t, run)
	assert.False(t, end.failed)
	want, err := NewWorkflowExecutor(&recordingCaller{}, nil).ExecuteWorkflow(context.Background(), twoSteps(), map[string]interface{}{"env": "prod"})
	require.NoError(t, err)
	assert.Equal(t, want, end.result, "the call returns what it always did")

	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusCompleted, kept.Status)
	assert.Nil(t, kept.State, "a completed run keeps no state")
	assert.Empty(t, kept.LeaseOwner)
	assert.JSONEq(t, `{"env":"prod"}`, string(kept.Input))
	assert.NotEmpty(t, kept.Result)
	assert.Equal(t, []runstore.EventType{runstore.EventStarted, runstore.EventCompleted}, eventTypes(t, store, run.ID))

	steps, err := store.Steps(context.Background(), run.ID)
	require.NoError(t, err)
	require.Len(t, steps, 2)
	assert.Equal(t, "first", steps[0].StepID)
	assert.Equal(t, 1, steps[0].Seq)
	assert.Equal(t, 1, steps[0].Attempt)
	assert.JSONEq(t, `{"env":"prod"}`, string(steps[0].Input))
	assert.JSONEq(t, `{"ok":true}`, string(steps[0].Result))
	assert.Equal(t, "second", steps[1].StepID)
	assert.Equal(t, []string{"x_read@" + run.ID + "/first/1", "x_write@" + run.ID + "/second/1"}, caller.keys(),
		"every call carries <run>/<step>/<attempt>")
}

func TestDriverKeepsTheDefaultsOfARunStartedWithoutArguments(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	var state json.RawMessage
	caller := &recordingCaller{respond: func(ctx context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_write" {
			run, _ := store.Get(ctx, runOf(ctx))
			state = run.State
		}
		return nil, nil
	}}
	d := testReplica(t, store, clk, caller, nil)
	run, end := d.start(context.Background(), twoSteps(), nil)
	require.NoError(t, end.err)
	assert.JSONEq(t, `{"env":"dev"}`, string(run.Input))
	st, err := decodeRunState(state)
	require.NoError(t, err)
	assert.Equal(t, map[string]interface{}{"env": "dev"}, st.Input, "a resume sees the defaults too")
}

func TestDriverCommitsEachStepBeforeTheNext(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	var seen *runstore.Run
	var seenSteps []runstore.Step
	caller := &recordingCaller{respond: func(ctx context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_write" {
			id := runOf(ctx)
			seen, _ = store.Get(ctx, id)
			seenSteps, _ = store.Steps(ctx, id)
		}
		return nil, nil
	}}
	d := testReplica(t, store, clk, caller, nil)
	_, end := d.start(context.Background(), twoSteps(), nil)
	require.NoError(t, end.err)

	require.NotNil(t, seen)
	assert.Equal(t, runstore.StatusRunning, seen.Status)
	st, err := decodeRunState(seen.State)
	require.NoError(t, err)
	assert.Equal(t, 1, st.Next, "the first step's state is kept before the second starts")
	assert.True(t, st.InFlight, "the second step is marked in flight")
	require.Len(t, seenSteps, 1)
	assert.Equal(t, "first", seenSteps[0].StepID)
}

func TestDriverFailsARunWhoseStepReturnsAnErrorResult(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_write" {
			return mcp.NewToolResultError("quota exceeded"), nil
		}
		return nil, nil
	}}
	d := testReplica(t, store, clk, caller, nil)
	run, end := d.start(context.Background(), twoSteps(), nil)
	require.NoError(t, end.err, "the call itself still returns the error result, as it always did")
	require.True(t, end.result.IsError)

	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusFailed, kept.Status, "a step's error result fails the run")
	assert.Equal(t, "step second returned an error result: quota exceeded", kept.Error)
	steps, err := store.Steps(context.Background(), run.ID)
	require.NoError(t, err)
	require.Len(t, steps, 3)
	assert.Equal(t, statusFailed, steps[1].Status)
	assert.Equal(t, "quota exceeded", steps[1].Error)
	assert.Equal(t, "cleanup", steps[2].StepID, "onFailure ran")
	assert.Equal(t, "x_cleanup@"+run.ID+"/onFailure.cleanup/1", caller.keys()[2])
	st, err := decodeRunState(kept.State)
	require.NoError(t, err)
	assert.Equal(t, 1, st.Next, "a failed run keeps the state a retry goes on from")
}

func TestDriverValidationFailureEndsTheRunBeforeItsFirstStep(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	wf := twoSteps()
	wf.Args["env"] = api.ArgDefinition{Type: "string", Required: true}
	run, end := d.start(context.Background(), wf, nil)
	require.Error(t, end.err)
	assert.Contains(t, end.err.Error(), "input validation failed")
	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusFailed, kept.Status)
	assert.Equal(t, []runstore.EventType{runstore.EventStarted, runstore.EventFailed}, eventTypes(t, store, run.ID))

	_, err = d.retry(context.Background(), run.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed before its first step")
}

// crashAt starts a run of workflow on d in a goroutine whose call of tool
// never returns, as if the replica stopped there, and returns the run.
func crashAt(t *testing.T, d *driver, caller *recordingCaller, tool string, workflow *api.Workflow) *runstore.Run {
	t.Helper()
	started := make(chan *runstore.Run, 1)
	caller.respond = func(ctx context.Context, called string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if called == tool {
			run, _ := d.cfg.store.Get(ctx, runOf(ctx))
			started <- run
			runtime.Goexit()
		}
		return nil, nil
	}
	go d.start(context.Background(), workflow, nil)
	return <-started
}

func TestDriverRepeatsAnInterruptedStepThatIsSafeToRepeat(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	a := testReplica(t, deadReplica{store}, clk, &recordingCaller{}, nil)
	run := crashAt(t, a, a.cfg.executor.toolCaller.(*recordingCaller), "x_write", twoSteps())

	callerB := &recordingCaller{}
	b := testReplica(t, store, clk, callerB, map[string]bool{"x_write": true})
	b.claim(context.Background())
	b.resumes.Wait()
	assert.Empty(t, callerB.keys(), "a run is not claimed while its lease lasts")

	clk.Step(defaultLease + time.Second)
	b.claim(context.Background())
	b.resumes.Wait()
	assert.Equal(t, []string{"x_write@" + run.ID + "/second/1"}, callerB.keys(),
		"the interrupted step is repeated with the same key; the step before it is not")
	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusCompleted, kept.Status)
	assert.Equal(t, []runstore.EventType{runstore.EventStarted, runstore.EventResumed, runstore.EventCompleted}, eventTypes(t, store, run.ID))
}

func TestDriverFailsAnInterruptedStepThatIsNotSafeToRepeat(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	a := testReplica(t, deadReplica{store}, clk, &recordingCaller{}, nil)
	run := crashAt(t, a, a.cfg.executor.toolCaller.(*recordingCaller), "x_write", twoSteps())

	callerB := &recordingCaller{}
	b := testReplica(t, store, clk, callerB, map[string]bool{"x_read": true})
	clk.Step(defaultLease + time.Second)
	b.claim(context.Background())
	b.resumes.Wait()

	assert.Equal(t, []string{"x_cleanup@" + run.ID + "/onFailure.cleanup/1"}, callerB.keys(), "only the cleanup runs")
	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusFailed, kept.Status)
	assert.Contains(t, kept.Error, "step second was interrupted")
	assert.Contains(t, kept.Error, "x_write")
}

func TestDriverHandsARunWithAnExpiredLeaseToAnotherReplica(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	release := make(chan struct{})
	inWrite := make(chan string, 1)
	callerA := &recordingCaller{respond: func(ctx context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_write" {
			inWrite <- runOf(ctx)
			<-release
		}
		return nil, nil
	}}
	a := testReplica(t, deadReplica{store}, clk, callerA, nil)
	ends := make(chan runEnd, 1)
	go func() {
		_, end := a.start(context.Background(), twoSteps(), nil)
		ends <- end
	}()
	runID := <-inWrite

	clk.Step(defaultLease + time.Second)
	b := testReplica(t, store, clk, &recordingCaller{}, map[string]bool{"x_write": true})
	b.claim(context.Background())
	b.resumes.Wait()
	close(release)
	end := <-ends

	require.Error(t, end.err)
	assert.Contains(t, end.err.Error(), "moved to another replica")
	kept, err := store.Get(context.Background(), runID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusCompleted, kept.Status, "the replica that holds the lease ends the run")
}

func TestDriverCancelsARunningRunBeforeItsNextStep(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	var d *driver
	caller := &recordingCaller{respond: func(ctx context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_read" {
			_, err := d.cancel(ctx, runOf(ctx))
			require.NoError(t, err)
		}
		return nil, nil
	}}
	d = testReplica(t, store, clk, caller, nil)
	run, end := d.start(context.Background(), twoSteps(), nil)
	require.True(t, end.cancelled)
	require.Error(t, end.err)
	assert.Contains(t, end.err.Error(), "cancelled before step second")
	assert.Equal(t, []string{"x_read@" + run.ID + "/first/1"}, caller.keys(), "neither the next step nor onFailure runs")

	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusCancelled, kept.Status)
	assert.True(t, kept.CancelRequested)
	assert.Equal(t, runstore.EventCancelled, eventTypes(t, store, run.ID)[1])

	_, err = d.cancel(context.Background(), run.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already ended")
}

func TestDriverCancelsAQueuedRunAtOnce(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	queued := &runstore.Run{ID: "11111111-2222-3333-4444-555555555555", Namespace: "muster", Workflow: "w",
		Spec: json.RawMessage(`{}`), Status: runstore.StatusQueued, CreatedAt: driverT0}
	require.NoError(t, store.Create(context.Background(), queued))
	got, err := d.cancel(context.Background(), queued.ID)
	require.NoError(t, err)
	assert.Equal(t, api.WorkflowRunCancelled, got.Status)
	claimed, err := store.Claim(context.Background(), "x", driverT0.Add(time.Hour), time.Minute, 10)
	require.NoError(t, err)
	assert.Empty(t, claimed, "a cancelled run is never claimed")
}

func TestDriverRetriesAFailedRunFromTheStepThatFailed(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	failing := true
	caller := &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_write" && failing {
			return nil, errors.New("backend down")
		}
		return nil, nil
	}}
	d := testReplica(t, store, clk, caller, nil)
	run, end := d.start(context.Background(), twoSteps(), nil)
	require.True(t, end.failed)

	failing = false
	retried, err := d.retry(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.WorkflowRunQueued, retried.Status)
	d.claim(context.Background())
	d.resumes.Wait()

	keys := caller.keys()
	assert.Equal(t, []string{
		"x_read@" + run.ID + "/first/1", "x_write@" + run.ID + "/second/1", "x_cleanup@" + run.ID + "/onFailure.cleanup/1",
		"x_write@" + run.ID + "/second/2",
	}, keys, "the retry is the failed step's second attempt; the step before it is not repeated")
	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusCompleted, kept.Status)
	assert.Empty(t, kept.Error)
	steps, err := store.Steps(context.Background(), run.ID)
	require.NoError(t, err)
	last := steps[len(steps)-1]
	assert.Equal(t, 2, last.Attempt)
	assert.Equal(t, len(steps), last.Seq)

	_, err = d.retry(context.Background(), run.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only a failed workflow run can be retried")
}

func TestDriverPrunesRunsPastRetention(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	run, end := d.start(context.Background(), twoSteps(), nil)
	require.NoError(t, end.err)
	clk.Step(DefaultRetention - time.Hour)
	d.prune(context.Background())
	_, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err, "kept within retention")
	clk.Step(2 * time.Hour)
	d.prune(context.Background())
	_, err = store.Get(context.Background(), run.ID)
	assert.ErrorIs(t, err, runstore.ErrNotFound)
}

func TestDriverShowsRunsToWhoMaySeeThem(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	alice := api.WithSubject(context.Background(), "alice")
	mine, end := d.start(alice, twoSteps(), nil)
	require.NoError(t, end.err)
	elsewhere := &runstore.Run{ID: "11111111-2222-3333-4444-555555555555", Namespace: "org-a", Workflow: "w",
		Spec: json.RawMessage(`{}`), Status: runstore.StatusCompleted, CreatedAt: driverT0,
		Starter: runstore.Starter{Kind: runstore.StarterPerson, Subject: "bob"}}
	require.NoError(t, store.Create(context.Background(), elsewhere))

	page, err := d.list(alice, &api.ListWorkflowRunsRequest{})
	require.NoError(t, err)
	require.Len(t, page.Runs, 1)
	assert.Equal(t, mine.ID, page.Runs[0].RunID)
	assert.Equal(t, "alice", page.Runs[0].StartedBy)
	_, err = d.get(alice, &api.GetWorkflowRunRequest{RunID: elsewhere.ID})
	assert.EqualError(t, err, "workflow run "+elsewhere.ID+" not found")

	bob := api.WithSubject(context.Background(), "bob")
	got, err := d.get(bob, &api.GetWorkflowRunRequest{RunID: elsewhere.ID, IncludeSteps: true})
	require.NoError(t, err, "the starter sees their run in any namespace")
	assert.Equal(t, "org-a", got.Namespace)

	full, err := d.get(alice, &api.GetWorkflowRunRequest{RunID: mine.ID, StepID: "second"})
	require.NoError(t, err)
	require.Len(t, full.Steps, 1)
	assert.Equal(t, "second", full.Steps[0].StepID)
	assert.Nil(t, full.Result, "the steps carry their own")
	_, err = d.get(alice, &api.GetWorkflowRunRequest{RunID: mine.ID, StepID: "third"})
	assert.ErrorContains(t, err, "step not found")

	summary, err := d.get(alice, &api.GetWorkflowRunRequest{RunID: mine.ID})
	require.NoError(t, err)
	assert.Empty(t, summary.Steps)
	assert.NotContains(t, summary.Result, api.FieldSteps, "without its steps, the result leaves out the step records")
}

func TestDriverEndsARunCancelledWhileNoReplicaRanIt(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	a := testReplica(t, deadReplica{store}, clk, &recordingCaller{}, nil)
	run := crashAt(t, a, a.cfg.executor.toolCaller.(*recordingCaller), "x_write", twoSteps())

	callerB := &recordingCaller{}
	b := testReplica(t, store, clk, callerB, map[string]bool{"x_write": true})
	got, err := b.cancel(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, api.WorkflowRunRunning, got.Status, "a running run ends before its next step")
	assert.True(t, got.CancelRequested)

	clk.Step(defaultLease + time.Second)
	b.claim(context.Background())
	b.resumes.Wait()
	assert.Empty(t, callerB.keys(), "neither the interrupted step nor onFailure runs")
	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusCancelled, kept.Status)
}

func TestDriverWorkerResumesAQueuedRunWhenWoken(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	failing := true
	retried := make(chan struct{})
	caller := &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		switch {
		case tool == "x_write" && failing:
			return mcp.NewToolResultError("not yet"), nil
		case tool == "x_write":
			close(retried)
		}
		return nil, nil
	}}
	d := testReplica(t, store, clk, caller, nil)
	run, end := d.start(context.Background(), twoSteps(), nil)
	require.True(t, end.failed)

	d.startWorker()
	failing = false
	_, err := d.retry(context.Background(), run.ID)
	require.NoError(t, err)
	<-retried
	d.stopWorker()

	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusCompleted, kept.Status, "the wake claimed it without waiting for a poll")
	assert.Zero(t, d.wakes.Load())
}

func TestDriverWaitsForTheToolsOfAResumedRun(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_write" {
			return nil, errors.New("down")
		}
		return nil, nil
	}}
	d := testReplica(t, store, clk, caller, nil)
	missing := []string{"x_write"}
	d.cfg.missingTools = func(context.Context, *api.Workflow) []string { return missing }
	run, _ := d.start(context.Background(), twoSteps(), nil)
	_, err := d.retry(context.Background(), run.ID)
	require.NoError(t, err)

	d.claim(context.Background())
	d.resumes.Wait()
	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusQueued, kept.Status, "put back while its tools are missing")
	require.NotNil(t, kept.WakeAt)
	assert.Equal(t, clk.Now().Add(toolsRetry), *kept.WakeAt)

	clk.Step(toolsPatience + toolsRetry)
	d.claim(context.Background())
	d.resumes.Wait()
	kept, err = store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusFailed, kept.Status, "failed once it waited longer than its patience")
	assert.Contains(t, kept.Error, "missing required tools: x_write")
}

// brokenStore refuses every write, as a database that went away.
type brokenStore struct{ runstore.Store }

func (brokenStore) Create(context.Context, *runstore.Run, ...runstore.Event) error {
	return errors.New("connection refused")
}

func TestDriverFailsTheCallWhenTheStoreCannotKeepItsRun(t *testing.T) {
	clk := testingclock.NewFakeClock(driverT0)
	caller := &recordingCaller{}
	d := testReplica(t, brokenStore{runstore.NewMemory()}, clk, caller, nil)
	run, end := d.start(context.Background(), twoSteps(), nil)
	assert.Nil(t, run)
	require.ErrorIs(t, end.err, errStore)
	assert.Contains(t, end.err.Error(), "connection refused")
	assert.Empty(t, caller.keys(), "no step runs without its run")
}

func TestDriverKeepsTheEndOfARunWhoseCallerWentAway(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	ctx, cancel := context.WithCancel(context.Background())
	caller := &recordingCaller{respond: func(callCtx context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_write" {
			cancel()
			return nil, callCtx.Err()
		}
		return nil, nil
	}}
	d := testReplica(t, store, clk, caller, nil)
	run, end := d.start(ctx, twoSteps(), nil)
	require.True(t, end.failed)
	kept, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.Equal(t, runstore.StatusFailed, kept.Status, "kept although the call's context ended")
	assert.Empty(t, kept.LeaseOwner, "no replica resumes it")
}
