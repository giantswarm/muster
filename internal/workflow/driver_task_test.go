package workflow

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

func TestTaskRunGoesOnWithoutItsCallerAndIsAwaited(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	release := make(chan struct{})
	caller := &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_write" {
			<-release
		}
		return nil, nil
	}}
	d := testReplica(t, store, clk, caller, nil)
	a := &Adapter{runs: d, client: nil}

	task := &api.WorkflowTask{}
	require.True(t, task.Claim())
	result := a.startTask(api.WithWorkflowTask(context.Background(), task), task, twoSteps(), nil)
	require.False(t, result.IsError)
	runID, created, ok := task.Run()
	require.True(t, ok, "the call names its run to its task")
	assert.Equal(t, driverT0, created)
	assert.False(t, task.Claim(), "only the call's own workflow takes its task")

	awaited := make(chan *api.WorkflowRun, 1)
	go func() {
		run, err := d.await(context.Background(), runID)
		assert.NoError(t, err)
		awaited <- run
	}()
	close(release)
	run := <-awaited
	assert.Equal(t, api.WorkflowRunCompleted, run.Status, "await returns once the run ended")
	d.resumes.Wait()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := d.await(ctx, "f3a1c1f0-0000-4000-8000-000000000000")
	assert.ErrorContains(t, err, "not found")
}

func TestTaskOfARunThatDoesNotValidateIsAnsweredAsTheCallWouldBe(t *testing.T) {
	d := testReplica(t, runstore.NewMemory(), testingclock.NewFakeClock(driverT0), &recordingCaller{}, nil)
	a := &Adapter{runs: d}
	task := &api.WorkflowTask{}
	result := a.startTask(context.Background(), task, childOf(), nil)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Content[0], "required field 'value' is missing")
	_, _, ok := task.Run()
	assert.False(t, ok)
}

func TestListOfTheCallersOwnRuns(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	mine := api.WithSubject(context.Background(), "ana")
	_, _ = d.start(mine, twoSteps(), nil)
	_, _ = d.start(api.WithSubject(context.Background(), "bo"), twoSteps(), nil)

	all, err := d.list(mine, &api.ListWorkflowRunsRequest{})
	require.NoError(t, err)
	assert.Len(t, all.Runs, 2, "every caller sees the runs of muster's namespace")
	own, err := d.list(mine, &api.ListWorkflowRunsRequest{Mine: true})
	require.NoError(t, err)
	require.Len(t, own.Runs, 1)
	assert.Equal(t, "ana", own.Runs[0].StartedBy)
	nobody, err := d.list(context.Background(), &api.ListWorkflowRunsRequest{Mine: true})
	require.NoError(t, err)
	assert.Empty(t, nobody.Runs)
}
