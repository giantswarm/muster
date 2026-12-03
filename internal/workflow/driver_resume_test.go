package workflow

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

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
