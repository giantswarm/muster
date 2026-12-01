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

// queuedOccurrences answers each poll with the next batch, then none.
func queuedOccurrences(batches *[][]api.MCPEventOccurrence) *fakePoller {
	return &fakePoller{next: func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
		cursor, next := "c", int64(1000)
		var events []api.MCPEventOccurrence
		if len(*batches) > 0 {
			events, *batches = (*batches)[0], (*batches)[1:]
		}
		return &api.MCPEventPollResult{Events: events, Cursor: &cursor, NextPollMs: &next}, nil
	}}
}

// occurrenceOf is an occurrence of event with data.
func occurrenceOf(event, id string, data map[string]interface{}) api.MCPEventOccurrence {
	raw, _ := json.Marshal(data)
	return api.MCPEventOccurrence{EventID: id, Name: event, Timestamp: "2026-12-01T10:00:00Z", Data: raw}
}

// asAlice is a call made by alice in session s1.
func asAlice() context.Context {
	return api.WithSessionID(api.WithSubject(context.Background(), "alice"), "s1")
}

func TestWaitOnAnEventEndsWithAnOccurrenceForWhichUntilHolds(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	batches := [][]api.MCPEventOccurrence{
		{occurrenceOf("x_ci_finished", "e1", map[string]interface{}{"green": false})},
		{occurrenceOf("x_ci_finished", "e2", map[string]interface{}{"green": true, "sha": "abc"})},
	}
	d := subscribedReplica(t, store, clk, queuedOccurrences(&batches))
	caller := &recordingCaller{}
	d.cfg.executor.toolCaller = caller
	wf := &api.Workflow{Name: "await-ci", Args: map[string]api.ArgDefinition{"pr": {Type: "string"}}, Steps: []api.WorkflowStep{
		{ID: "ci", Wait: &api.WorkflowWait{
			Event: &api.WorkflowEvent{Name: "x_ci_finished", Arguments: map[string]interface{}{"pr": "{{ .input.pr }}"}},
			Until: "{{ .event.data.green }}", Timeout: "1h",
		}},
		{ID: "merge", Tool: "x_merge", Args: map[string]interface{}{"sha": "{{ .results.ci.event.data.sha }}"}},
	}}

	run, end := d.start(asAlice(), wf, map[string]interface{}{"pr": "7"})
	require.NotNil(t, end.suspended)
	assert.Equal(t, "x_ci_finished", end.suspended.wait.Event)
	subs, err := store.Subscriptions(context.Background())
	require.NoError(t, err)
	require.Len(t, subs, 1)
	assert.JSONEq(t, `{"pr":"7"}`, string(subs[0].Arguments), "the arguments render from the run's state")
	assert.Equal(t, "alice", subs[0].Starter.Subject, "the run subscribes as its starter")
	assert.Equal(t, []string{subs[0].ID}, keptRun(t, store, run.ID).Subscriptions)

	tick(d)
	woken := keptRun(t, store, run.ID)
	require.NotNil(t, woken.WakeAt)
	assert.Equal(t, driverT0, *woken.WakeAt, "an occurrence wakes the run")
	settle(t, d)
	assert.Equal(t, runstore.StatusWaiting, keptRun(t, store, run.ID).Status, "until does not hold for it")

	clk.Step(2 * time.Second)
	tick(d)
	settle(t, d)
	done := keptRun(t, store, run.ID)
	require.Equal(t, runstore.StatusCompleted, done.Status)
	assert.Empty(t, done.Subscriptions)
	assert.Equal(t, []string{"x_merge@" + run.ID + "/merge/1"}, caller.keys())
	assert.Equal(t, "abc", caller.calls[0].args["sha"], "the occurrence that ended the wait is its result's event")
}

func TestWaitOnAnEventTimesOut(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	var batches [][]api.MCPEventOccurrence
	d := subscribedReplica(t, store, clk, queuedOccurrences(&batches))
	wf := &api.Workflow{Name: "await", Steps: []api.WorkflowStep{
		{ID: "ci", Wait: &api.WorkflowWait{Event: &api.WorkflowEvent{Name: "x_ci_finished"}, Timeout: "1m"}, AllowFailure: true},
	}}
	run, end := d.start(asAlice(), wf, nil)
	require.NotNil(t, end.suspended)
	clk.Step(time.Minute)
	settle(t, d)
	assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, run.ID).Status)
	assert.Equal(t, false, stepResult(t, store, run.ID, 1)["satisfied"])
}

func TestCancelWhenOnAnEventCancelsTheRun(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	batches := [][]api.MCPEventOccurrence{
		{occurrenceOf("x_issue_changed", "e1", map[string]interface{}{"state": "open"})},
		{occurrenceOf("x_issue_changed", "e2", map[string]interface{}{"state": "closed"})},
	}
	d := subscribedReplica(t, store, clk, queuedOccurrences(&batches))
	caller := &recordingCaller{}
	d.cfg.executor.toolCaller = caller
	wf := &api.Workflow{
		Name: "item",
		Args: map[string]api.ArgDefinition{"issue": {Type: "string"}},
		CancelWhen: &api.WorkflowCancelWhen{
			Event: &api.WorkflowEvent{Name: "x_issue_changed", Arguments: map[string]interface{}{"issue": "{{ .input.issue }}"}},
			Until: `{{ eq .event.data.state "closed" }}`,
		},
		OnCancel: []api.WorkflowSubStep{{ID: "unclaim", Tool: "x_unclaim"}},
		Steps:    []api.WorkflowStep{{ID: "review", Wait: &api.WorkflowWait{Signal: "done", Timeout: "24h"}}},
	}

	run, end := d.start(asAlice(), wf, map[string]interface{}{"issue": "i-1"})
	require.NotNil(t, end.suspended)
	subs, err := store.Subscriptions(context.Background())
	require.NoError(t, err)
	require.Len(t, subs, 1, "the run subscribes when it is created")
	assert.Equal(t, []string{subs[0].ID}, keptRun(t, store, run.ID).Subscriptions)

	tick(d)
	settle(t, d)
	assert.Equal(t, runstore.StatusWaiting, keptRun(t, store, run.ID).Status)

	clk.Step(2 * time.Second)
	tick(d)
	settle(t, d)
	assert.Equal(t, runstore.StatusCancelled, keptRun(t, store, run.ID).Status)
	assert.Equal(t, []string{"x_unclaim@" + run.ID + "/onCancel.unclaim/1"}, caller.keys())
}
