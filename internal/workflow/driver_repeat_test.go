package workflow

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// roundCaller answers x_try with {"ok": <its round argument is at least
// okFrom>}.
func roundCaller(okFrom int) *recordingCaller {
	return &recordingCaller{respond: func(_ context.Context, tool string, args map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool != "x_try" {
			return nil, nil
		}
		round, _ := strconv.Atoi(fmt.Sprint(args["round"]))
		return mcp.NewToolResultText(fmt.Sprintf(`{"ok": %t}`, round >= okFrom)), nil
	}}
}

// retrying is a workflow that tries until x_try answers ok, at most max
// rounds.
func retrying(maxRounds int) *api.Workflow {
	return &api.Workflow{Name: "retrying", Steps: []api.WorkflowStep{
		{ID: "loop", Repeat: &api.WorkflowRepeat{
			Steps: []api.WorkflowStep{{ID: "try", Tool: "x_try", Args: map[string]interface{}{"round": "{{ .repeat.round }}"}}},
			Until: "{{ .results.try.ok }}",
			Max:   maxRounds,
		}},
	}}
}

func TestRepeatRunsItsBodyUntilItHolds(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := roundCaller(2)
	d := testReplica(t, store, clk, caller, nil)

	run, end := d.start(context.Background(), retrying(3), nil)
	require.NoError(t, end.err)
	assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, run.ID).Status)
	assert.Equal(t, []string{"x_try@" + run.ID + "/try_1/1", "x_try@" + run.ID + "/try_2/1"}, caller.keys(),
		"each round's calls are named by their round")
	assert.Equal(t, []string{"try", "try", "loop"}, stepIDs(t, store, run.ID))
	assert.Equal(t, false, stepResult(t, store, run.ID, 1)["ok"], "each round's row keeps that round's result")
	assert.Equal(t, true, stepResult(t, store, run.ID, 2)["ok"])
	assert.Equal(t, map[string]interface{}{"rounds": float64(2), "satisfied": true}, stepResult(t, store, run.ID, 3))
}

func TestRepeatFailsAfterItsLastRound(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := roundCaller(5)
	d := testReplica(t, store, clk, caller, nil)

	run, end := d.start(context.Background(), retrying(2), nil)
	assert.True(t, end.failed)
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusFailed, kept.Status)
	assert.Contains(t, kept.Error, "until did not hold after 2 rounds")
	assert.Len(t, caller.keys(), 2)
}

func TestRepeatGoesOnAfterAWaitInItsBody(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := &recordingCaller{}
	d := testReplica(t, store, clk, caller, nil)
	wf := &api.Workflow{Name: "review-loop", Steps: []api.WorkflowStep{
		{ID: "loop", Repeat: &api.WorkflowRepeat{
			Steps: []api.WorkflowStep{
				{ID: "work", Tool: "x_work"},
				{ID: "review", Wait: &api.WorkflowWait{Signal: "review", Timeout: "24h"}},
			},
			Until: `{{ eq .signals.review.data.verdict "approved" }}`,
			Max:   3,
		}},
		{ID: "merge", Tool: "x_merge"},
	}}
	run, end := d.start(context.Background(), wf, nil)
	require.NotNil(t, end.suspended)
	assert.Equal(t, "loop.review", end.suspended.wait.Step, "a body step that waits is named by its repeat")

	for _, verdict := range []string{"changes", "approved"} {
		_, err := d.signal(context.Background(), &api.SignalWorkflowRunRequest{RunID: run.ID, Name: "review", Data: map[string]interface{}{"verdict": verdict}})
		require.NoError(t, err)
		settle(t, d)
	}
	assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, run.ID).Status)
	assert.Equal(t, []string{
		"x_work@" + run.ID + "/work_1/1", "x_work@" + run.ID + "/work_2/1", "x_merge@" + run.ID + "/merge/1",
	}, caller.keys())
	assert.Equal(t, []string{"work", "review", "work", "review", "loop", "merge"}, stepIDs(t, store, run.ID))
}

func TestRetryOfAFailedWaitBeginsItAgain(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	wf := &api.Workflow{Name: "await", Steps: []api.WorkflowStep{{ID: "w", Wait: &api.WorkflowWait{Signal: "go", Timeout: "1h"}}}}
	run, _ := d.start(context.Background(), wf, nil)
	clk.Step(2 * time.Hour)
	settle(t, d)
	require.Equal(t, runstore.StatusFailed, keptRun(t, store, run.ID).Status)

	_, err := d.retry(context.Background(), run.ID)
	require.NoError(t, err)
	settle(t, d)
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusWaiting, kept.Status, "the retried wait waits again, with a new deadline")
	assert.Equal(t, driverT0.Add(3*time.Hour), *kept.WakeAt)
}
