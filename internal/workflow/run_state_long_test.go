package workflow

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

func TestRunStateKeepsWhereALongStepIs(t *testing.T) {
	since, deadline := driverT0, driverT0.Add(time.Hour)
	st := newRunState(map[string]interface{}{"pr": "7"}, false)
	st.Next, st.Depth, st.SignalSeq, st.CancelChecks = 2, 3, 41, 4
	st.Progress = &stepProgress{Round: 2, Body: 1, Inner: &stepProgress{Since: &since, Deadline: &deadline, Checks: 5, SignalSeq: 40}}
	st.Waiting = &api.WorkflowRunWait{Step: "loop.review", For: "signal review", Signal: "review", Deadline: &deadline}
	st.Signals = map[string]runSignal{"review": {Data: map[string]interface{}{"verdict": "changes"}, At: since, Seq: 41}}
	st.Taken = map[string]int64{"review": 12}
	st.CancelChecked = &since

	raw, err := st.encode()
	require.NoError(t, err)
	back, err := decodeRunState(raw)
	require.NoError(t, err)
	assert.Equal(t, st.Progress, back.Progress)
	assert.Equal(t, st.Waiting, back.Waiting)
	assert.Equal(t, st.Signals, back.Signals)
	assert.Equal(t, st.Taken, back.Taken)
	assert.Equal(t, st.CancelChecked, back.CancelChecked)
	assert.Equal(t, []int{2, 3, 4}, []int{back.Next, back.Depth, back.CancelChecks})
	assert.Equal(t, int64(41), back.SignalSeq)

	settled := back.settled()
	assert.Nil(t, settled.Progress, "a retry begins the step again")
	assert.Nil(t, settled.Waiting)
	assert.Equal(t, st.Signals, settled.Signals, "signals outlive the step")
}

func TestSignalsAreTakenOnce(t *testing.T) {
	st := newRunState(nil, false)
	assert.False(t, st.untakenSignal("go"))
	view := st.signalValues()
	st.addSignal(json.RawMessage(`{"name":"go","data":{"n":1}}`), driverT0, 5)
	assert.True(t, st.untakenSignal("go"))
	assert.Equal(t, map[string]interface{}{"data": map[string]interface{}{"n": float64(1)}, "at": driverT0.Format(time.RFC3339Nano)}, view["go"],
		"a context made before the signal was read sees it")
	st.takeSignal("go")
	assert.False(t, st.untakenSignal("go"))
	st.addSignal(json.RawMessage(`{"name":"go"}`), driverT0, 9)
	assert.True(t, st.untakenSignal("go"), "a newer signal of the name is not taken")
	st.addSignal(json.RawMessage(`not json`), driverT0, 11)
	assert.Equal(t, int64(11), st.SignalSeq, "an unreadable signal is passed over")
}

func TestWaitingCallAnswersWithTheRunAndWhatItWaitsFor(t *testing.T) {
	next, deadline := driverT0.Add(time.Minute), driverT0.Add(time.Hour)
	answer := waitingAnswer(&runstore.Run{ID: "run-1"}, &suspension{wakeAt: &next, wait: api.WorkflowRunWait{Step: "ci", For: "its until condition", Deadline: &deadline}})
	assert.JSONEq(t, `{"run_id":"run-1","status":"waiting","waiting":{"step":"ci","for":"its until condition",
		"next_check":"2026-12-01T10:01:00Z","deadline":"2026-12-01T11:00:00Z"}}`, answer)
}

func TestGetShowsWhatAWaitingRunWaitsFor(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	wf := &api.Workflow{Name: "await", Steps: []api.WorkflowStep{{ID: "go", Wait: &api.WorkflowWait{Signal: "go", Timeout: "1h"}}}}
	run, _ := d.start(context.Background(), wf, nil)
	got, err := d.get(context.Background(), &api.GetWorkflowRunRequest{RunID: run.ID})
	require.NoError(t, err)
	require.NotNil(t, got.Waiting)
	assert.Equal(t, "signal go", got.Waiting.For)
	assert.Equal(t, driverT0.Add(time.Hour), *got.Waiting.Deadline)
}

func TestSignalToolChecksItsArguments(t *testing.T) {
	a := &Adapter{runs: testReplica(t, runstore.NewMemory(), testingclock.NewFakeClock(driverT0), &recordingCaller{}, nil)}
	res, err := a.ExecuteTool(context.Background(), "workflow_run_signal", map[string]interface{}{"name": "go"})
	require.NoError(t, err)
	assert.Equal(t, []interface{}{"run_id is required"}, res.Content)
	res, err = a.ExecuteTool(context.Background(), "workflow_run_signal", map[string]interface{}{"run_id": "r"})
	require.NoError(t, err)
	assert.Equal(t, []interface{}{"name is required"}, res.Content)
	res, err = a.ExecuteTool(context.Background(), "workflow_run_signal", map[string]interface{}{"run_id": "r", "name": "go"})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, res.Content[0], "workflow run r not found")
}
