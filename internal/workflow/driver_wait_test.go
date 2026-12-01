package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// settle lets d's worker claim and drive every run due now, as long as a run
// ends or wakes another.
func settle(t *testing.T, d *driver) {
	t.Helper()
	for i := 0; i < 20; i++ {
		d.claim(context.Background())
		d.resumes.Wait()
	}
}

// keptRun returns the run as the store keeps it.
func keptRun(t *testing.T, store runstore.Store, id string) *runstore.Run {
	t.Helper()
	run, err := store.Get(context.Background(), id)
	require.NoError(t, err)
	return run
}

// stepIDs are the step IDs of a run's step rows, in order.
func stepIDs(t *testing.T, store runstore.Store, id string) []string {
	t.Helper()
	steps, err := store.Steps(context.Background(), id)
	require.NoError(t, err)
	ids := make([]string, 0, len(steps))
	for _, s := range steps {
		ids = append(ids, s.StepID)
	}
	return ids
}

// stepResult is the result of a run's step row seq (from 1).
func stepResult(t *testing.T, store runstore.Store, id string, seq int) map[string]interface{} {
	t.Helper()
	steps, err := store.Steps(context.Background(), id)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(steps), seq)
	var result map[string]interface{}
	require.NoError(t, json.Unmarshal(steps[seq-1].Result, &result))
	return result
}

// answering returns a caller whose tool answers with what answer returns.
func answering(tool string, answer func() string) *recordingCaller {
	return &recordingCaller{respond: func(_ context.Context, called string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if called == tool {
			return mcp.NewToolResultText(answer()), nil
		}
		return nil, nil
	}}
}

func TestWaitChecksItsStepsUntilTheyHold(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	var green atomic.Bool
	caller := answering("x_ci", func() string {
		if green.Load() {
			return `{"green": true}`
		}
		return `{"green": false}`
	})
	d := testReplica(t, store, clk, caller, nil)
	wf := &api.Workflow{Name: "await-ci", Steps: []api.WorkflowStep{
		{ID: "ci", Wait: &api.WorkflowWait{
			Steps: []api.WorkflowSubStep{{ID: "status", Tool: "x_ci"}},
			Until: "{{ .results.status.green }}", Every: "1m", Timeout: "1h",
		}},
		{ID: "merge", Tool: "x_merge"},
	}}

	run, end := d.start(context.Background(), wf, nil)
	require.NotNil(t, end.suspended, "the call returns while the run waits")
	assert.Equal(t, "ci", end.suspended.wait.Step)
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusWaiting, kept.Status)
	assert.Equal(t, driverT0.Add(time.Minute), *kept.WakeAt, "due again at the next check")
	assert.Empty(t, kept.LeaseOwner, "a waiting run holds no lease")

	settle(t, d)
	assert.Len(t, caller.keys(), 1, "nothing is checked before the run is due")

	clk.Step(time.Minute)
	settle(t, d)
	kept = keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusWaiting, kept.Status, "a check that does not hold waits again")
	assert.Equal(t, driverT0.Add(2*time.Minute), *kept.WakeAt)

	green.Store(true)
	clk.Step(time.Minute)
	settle(t, d)
	kept = keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCompleted, kept.Status)
	assert.Equal(t, []string{
		"x_ci@" + run.ID + "/status_1/1", "x_ci@" + run.ID + "/status_2/1", "x_ci@" + run.ID + "/status_3/1",
		"x_merge@" + run.ID + "/merge/1",
	}, caller.keys(), "every check's read is a call of its own")
	assert.Equal(t, []string{"status", "ci", "merge"}, stepIDs(t, store, run.ID), "only the check that ended the wait is kept")
	assert.Equal(t, map[string]interface{}{"satisfied": true, "timedOut": false, "checks": float64(3), "since": driverT0.Format(time.RFC3339Nano)},
		stepResult(t, store, run.ID, 2))
	assert.Equal(t, []runstore.EventType{runstore.EventStarted, runstore.EventWaiting, runstore.EventCompleted},
		eventTypes(t, store, run.ID), "the checks that did not hold add no events")
}

func TestWaitThatTimesOutFailsItsRunUnlessItMayFail(t *testing.T) {
	for _, allowFailure := range []bool{false, true} {
		store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
		caller := &recordingCaller{}
		d := testReplica(t, store, clk, caller, nil)
		wf := &api.Workflow{
			Name: "await-approval",
			Steps: []api.WorkflowStep{
				{ID: "approval", AllowFailure: allowFailure, Wait: &api.WorkflowWait{Signal: "approve", Timeout: "2h"}},
				{ID: "after", Tool: "x_after"},
			},
			OnFailure: []api.WorkflowSubStep{{ID: "cleanup", Tool: "x_cleanup"}},
		}
		run, end := d.start(context.Background(), wf, nil)
		require.NotNil(t, end.suspended)
		assert.Equal(t, driverT0.Add(2*time.Hour), *keptRun(t, store, run.ID).WakeAt, "a signal wait sleeps until its deadline")

		clk.Step(2 * time.Hour)
		settle(t, d)
		kept := keptRun(t, store, run.ID)
		if !allowFailure {
			assert.Equal(t, runstore.StatusFailed, kept.Status)
			assert.Contains(t, kept.Error, "wait approval timed out after 2h")
			assert.Equal(t, []string{"x_cleanup@" + run.ID + "/onFailure.cleanup/1"}, caller.keys())
			continue
		}
		assert.Equal(t, runstore.StatusCompleted, kept.Status, "allowFailure lets the run go on")
		assert.Equal(t, []string{"x_after@" + run.ID + "/after/1"}, caller.keys())
		assert.Equal(t, true, stepResult(t, store, run.ID, 1)["timedOut"])
	}
}

func TestWaitWhoseReadStepFailsFailsItsRunUnlessItMayFail(t *testing.T) {
	for _, allowFailure := range []bool{false, true} {
		store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
		caller := &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
			if tool == "x_ci" {
				return nil, errors.New("ci is down")
			}
			return nil, nil
		}}
		d := testReplica(t, store, clk, caller, nil)
		wf := &api.Workflow{Name: "await-ci", Steps: []api.WorkflowStep{
			{ID: "ci", AllowFailure: allowFailure, Wait: &api.WorkflowWait{
				Steps: []api.WorkflowSubStep{{ID: "status", Tool: "x_ci"}}, Until: "{{ .results.status.green }}", Timeout: "1h",
			}},
		}}
		run, end := d.start(context.Background(), wf, nil)
		assert.Nil(t, end.suspended)
		kept := keptRun(t, store, run.ID)
		assert.Equal(t, []string{"status", "ci"}, stepIDs(t, store, run.ID))
		if allowFailure {
			assert.Equal(t, runstore.StatusCompleted, kept.Status)
			continue
		}
		assert.Equal(t, runstore.StatusFailed, kept.Status)
		assert.Contains(t, kept.Error, "ci is down")
	}
}

func TestSignalWakesAWaitingRunAtOnce(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	wf := &api.Workflow{
		Name: "two-approvals",
		Steps: []api.WorkflowStep{
			{ID: "first", Wait: &api.WorkflowWait{Signal: "approve", Timeout: "24h"}},
			{ID: "second", Wait: &api.WorkflowWait{Signal: "approve", Timeout: "24h"}},
		},
		Output: map[string]interface{}{"by": "{{ .signals.approve.data.by }}"},
	}
	run, _ := d.start(context.Background(), wf, nil)

	signalled, err := d.signal(context.Background(), &api.SignalWorkflowRunRequest{RunID: run.ID, Name: "approve", Data: map[string]interface{}{"by": "ana"}})
	require.NoError(t, err)
	assert.Equal(t, driverT0, *signalled.WakeAt, "the signal makes the run due now")
	settle(t, d)
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusWaiting, kept.Status, "a signal one wait took does not end the next")
	st, err := decodeRunState(kept.State)
	require.NoError(t, err)
	assert.Equal(t, "second", st.Waiting.Step)

	_, err = d.signal(context.Background(), &api.SignalWorkflowRunRequest{RunID: run.ID, Name: "approve", Data: map[string]interface{}{"by": "bo"}})
	require.NoError(t, err)
	settle(t, d)
	kept = keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCompleted, kept.Status)
	assert.JSONEq(t, `{"by":"bo"}`, string(kept.Result), "the latest signal of a name is .signals.<name>")

	_, err = d.signal(context.Background(), &api.SignalWorkflowRunRequest{RunID: run.ID, Name: "approve"})
	assert.ErrorContains(t, err, "already ended")
	_, err = d.signal(context.Background(), &api.SignalWorkflowRunRequest{RunID: run.ID, Name: "not a name"})
	assert.ErrorContains(t, err, "letters, digits or underscores")
	_, err = d.signal(context.Background(), &api.SignalWorkflowRunRequest{RunID: "f3a1c1f0-0000-4000-8000-000000000000", Name: "approve"})
	assert.ErrorContains(t, err, "not found")
}

// signalWhileSuspending sends a signal to a run as it is about to be kept
// waiting: the signal sees it still running.
type signalWhileSuspending struct {
	runstore.Store
	d *driver
}

func (s signalWhileSuspending) Checkpoint(ctx context.Context, owner string, run *runstore.Run, steps []runstore.Step, events []runstore.Event) (bool, error) {
	if run.Status == runstore.StatusWaiting {
		if _, err := s.d.signal(ctx, &api.SignalWorkflowRunRequest{RunID: run.ID, Name: "go"}); err != nil {
			return false, err
		}
	}
	return s.Store.Checkpoint(ctx, owner, run, steps, events)
}

func TestSignalThatCameWhileTheRunStillRanWakesIt(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	d.cfg.store = signalWhileSuspending{Store: store, d: d}
	wf := &api.Workflow{Name: "await-go", Steps: []api.WorkflowStep{{ID: "go", Wait: &api.WorkflowWait{Signal: "go", Timeout: "24h"}}}}

	run, end := d.start(context.Background(), wf, nil)
	require.NotNil(t, end.suspended)
	assert.Equal(t, driverT0, *keptRun(t, store, run.ID).WakeAt, "the run is due at once, not at its deadline")
	d.cfg.store = store
	settle(t, d)
	assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, run.ID).Status)
}

func TestEndStepEndsTheRunWhenItsConditionHolds(t *testing.T) {
	for _, end := range []bool{true, false} {
		store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
		caller := &recordingCaller{}
		d := testReplica(t, store, clk, caller, nil)
		wf := &api.Workflow{
			Name: "maybe-done",
			Args: map[string]api.ArgDefinition{"done": {Type: "boolean"}},
			Steps: []api.WorkflowStep{
				{ID: "first", Tool: "x_first"},
				{ID: "stop", End: true, Condition: &api.WorkflowCondition{Template: "{{ .input.done }}"}},
				{ID: "rest", Tool: "x_rest"},
			},
			Output: map[string]interface{}{"done": "{{ .input.done }}"},
		}
		run, result := d.start(context.Background(), wf, map[string]interface{}{"done": end})
		require.NoError(t, result.err)
		assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, run.ID).Status)
		assert.Equal(t, !end, len(caller.keys()) == 2, "the steps after an end that applied do not run")
		assert.JSONEq(t, `{"done":`+map[bool]string{true: "true", false: "false"}[end]+`}`, firstText(result.result), "the output renders")
	}
}

func TestLongStepsNeedARun(t *testing.T) {
	wf := &api.Workflow{Name: "sleepy", Steps: []api.WorkflowStep{{ID: "w", Wait: &api.WorkflowWait{Signal: "go", Timeout: "1h"}}}}
	_, err := NewWorkflowExecutor(&recordingCaller{}, nil).ExecuteWorkflow(context.Background(), wf, nil)
	assert.ErrorContains(t, err, "only a workflow run does")
}
