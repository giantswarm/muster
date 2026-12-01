package workflow

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// pollRuns polls core_workflow_run of a and fails the test on a refusal.
func pollRuns(t *testing.T, ctx context.Context, a *Adapter, args map[string]any, cursor *string) *api.MCPEventPollResult {
	t.Helper()
	res, err := runEventSource{a: a}.PollEvents(ctx, api.MCPEventPollRequest{Name: RunEventName, Arguments: args, Cursor: cursor})
	require.NoError(t, err)
	require.NotNil(t, res.Cursor)
	return res
}

// runEventsOf decodes the payloads of a poll's events.
func runEventsOf(t *testing.T, res *api.MCPEventPollResult) []runEventData {
	t.Helper()
	out := make([]runEventData, 0, len(res.Events))
	for _, o := range res.Events {
		var d runEventData
		require.NoError(t, json.Unmarshal(o.Data, &d))
		assert.Equal(t, RunEventName, o.Name)
		assert.Equal(t, d.At, o.Timestamp)
		require.NotNil(t, o.Cursor, "each event carries the cursor after it")
		out = append(out, d)
	}
	return out
}

func TestRunEventsFollowAWorkflowCall(t *testing.T) {
	a, fail := runsAdapter(t)
	ctx := context.Background()
	start := pollRuns(t, ctx, a, nil, nil)
	assert.Empty(t, start.Events, "a null cursor starts from now")
	assert.Equal(t, int64(1000), *start.NextPollMs)

	_, body := call(t, a, "action_two", map[string]interface{}{})
	runID := body[api.FieldRunID].(string)
	*fail = true
	_, failed := call(t, a, "action_two", map[string]interface{}{})
	failedID := failed[api.FieldRunID].(string)

	res := pollRuns(t, ctx, a, nil, start.Cursor)
	got := runEventsOf(t, res)
	require.Len(t, got, 4)
	assert.Equal(t, runEventData{RunID: runID, Workflow: "two", Namespace: "muster", Type: "started", Status: "running", At: got[0].At}, got[0])
	assert.Equal(t, "completed", got[1].Type)
	assert.Equal(t, "completed", got[1].Status)
	assert.Equal(t, failedID, got[3].RunID)
	assert.Equal(t, "failed", got[3].Status)
	assert.Contains(t, got[3].Error, "backend down", "a failed event says why")
	assert.False(t, res.HasMore)
	assert.Equal(t, *res.Events[3].Cursor, *res.Cursor, "the cursor is after the last event")

	again := pollRuns(t, ctx, a, nil, res.Cursor)
	assert.Empty(t, again.Events, "a cursor resumes after what was read")

	onlyFailed := pollRuns(t, ctx, a, map[string]any{"types": []any{"failed"}, "workflow": "two"}, start.Cursor)
	require.Len(t, onlyFailed.Events, 1)
	assert.Equal(t, failedID, runEventsOf(t, onlyFailed)[0].RunID)
	none := pollRuns(t, ctx, a, map[string]any{"workflow": "other"}, start.Cursor)
	assert.Empty(t, none.Events)
	assert.Equal(t, *res.Cursor, *none.Cursor, "a poll that found nothing goes on from the head")

	one := 1
	first, err := runEventSource{a: a}.PollEvents(ctx, api.MCPEventPollRequest{Name: RunEventName, Cursor: start.Cursor, MaxEvents: &one})
	require.NoError(t, err)
	require.Len(t, first.Events, 1)
	assert.True(t, first.HasMore)
	assert.Equal(t, *first.Events[0].Cursor, *first.Cursor)
	rest := pollRuns(t, ctx, a, nil, first.Cursor)
	assert.Len(t, rest.Events, 3)
}

func TestRunEventsShowWhatARunListShows(t *testing.T) {
	a, _ := runsAdapter(t)
	store := a.runs.cfg.store
	ctx := context.Background()
	start := pollRuns(t, ctx, a, nil, nil)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, r := range []*runstore.Run{
		{ID: uuid.NewString(), Namespace: "org", Workflow: "w", Subject: "issue-1", Status: runstore.StatusRunning, CreatedAt: now,
			Starter: runstore.Starter{Kind: runstore.StarterPerson, Subject: "alice"}},
		{ID: uuid.NewString(), Namespace: "org", Workflow: "w", Status: runstore.StatusRunning, CreatedAt: now,
			Starter: runstore.Starter{Kind: runstore.StarterPerson, Subject: "carol"}},
		{ID: uuid.NewString(), Namespace: "muster", Workflow: "w", Subject: "issue-1", Status: runstore.StatusRunning, CreatedAt: now},
	} {
		require.NoError(t, store.Create(ctx, r, runstore.Event{RunID: r.ID, Namespace: r.Namespace, Workflow: r.Workflow, Type: runstore.EventStarted, At: now}))
	}
	seen := func(ctx context.Context, args map[string]any) []string {
		var out []string
		for _, d := range runEventsOf(t, pollRuns(t, ctx, a, args, start.Cursor)) {
			out = append(out, d.Namespace+"/"+d.Subject)
		}
		return out
	}
	alice := api.WithSubject(ctx, "alice")
	bob := api.WithSubject(ctx, "bob")
	assert.ElementsMatch(t, []string{"org/issue-1", "muster/issue-1"}, seen(alice, nil), "alice sees muster's runs and hers")
	assert.ElementsMatch(t, []string{"muster/issue-1"}, seen(bob, nil), "bob does not see alice's run elsewhere")
	assert.Equal(t, []string{"org/issue-1"}, seen(alice, map[string]any{"namespace": "org"}))
	assert.Equal(t, []string{"muster/issue-1"}, seen(bob, map[string]any{"subject": "issue-1"}))
	assert.Empty(t, seen(bob, map[string]any{"namespace": "org"}))
}

func TestRunEventsRefuseWrongArgumentsAndCursors(t *testing.T) {
	a, _ := runsAdapter(t)
	src := runEventSource{a: a}
	bad := "not-a-cursor"
	for name, req := range map[string]api.MCPEventPollRequest{
		"unknown argument": {Arguments: map[string]any{"workflo": "two"}},
		"wrong type":       {Arguments: map[string]any{"workflow": 3}},
		"unknown type":     {Arguments: map[string]any{"types": []any{"ended"}}},
		"cursor":           {Cursor: &bad},
	} {
		_, err := src.PollEvents(context.Background(), req)
		e, ok := api.AsMCPEventError(err)
		require.True(t, ok, name)
		assert.Equal(t, -32602, e.Code, name)
	}
}

func TestRunEventsReplayAndTruncate(t *testing.T) {
	a, _ := runsAdapter(t)
	ctx := context.Background()
	start := pollRuns(t, ctx, a, nil, nil)
	_, body := call(t, a, "action_two", map[string]interface{}{})
	runID := body[api.FieldRunID].(string)

	hour := int64(time.Hour / time.Millisecond)
	replay, err := runEventSource{a: a}.PollEvents(ctx, api.MCPEventPollRequest{Name: RunEventName, MaxAgeMs: &hour})
	require.NoError(t, err)
	assert.Len(t, replay.Events, 2, "a null cursor with maxAgeMs replays what happened since")
	assert.False(t, replay.Truncated)

	_, err = a.runs.cfg.store.Prune(ctx, a.runs.now().Add(time.Hour))
	require.NoError(t, err)
	res := pollRuns(t, ctx, a, nil, start.Cursor)
	assert.True(t, res.Truncated, "a cursor behind what retention deleted is truncated")
	assert.Empty(t, res.Events)
	after := pollRuns(t, ctx, a, nil, res.Cursor)
	assert.False(t, after.Truncated, "and goes on from there")
	got := runEventsOf(t, replay)
	assert.Equal(t, runID, got[0].RunID)
}

func TestRunEventsWakeTheirFollowers(t *testing.T) {
	a, _ := runsAdapter(t)
	ctx, cancel := context.WithCancel(context.Background())
	src := runEventSource{a: a}
	all := src.WatchEvents(ctx, RunEventName, nil)
	two := src.WatchEvents(ctx, RunEventName, map[string]any{"workflow": "two"})
	other := src.WatchEvents(ctx, RunEventName, map[string]any{"workflow": "other"})
	assert.Equal(t, 3, a.runEvents.watching())

	call(t, a, "action_two", map[string]interface{}{})
	for name, ch := range map[string]<-chan struct{}{"every workflow": all, "the workflow": two} {
		select {
		case <-ch:
		default:
			t.Errorf("a watcher of %s is woken by the run's events", name)
		}
	}
	select {
	case <-other:
		t.Error("a watcher of another workflow is not woken")
	default:
	}
	cancel()
	a.runEvents.notify([]runstore.Event{{Workflow: "two"}})
	assert.Zero(t, a.runEvents.watching(), "a watch ends with its context")
}

func TestRunEventTypeIsListed(t *testing.T) {
	types, err := runEventSource{}.ListEventTypes(context.Background())
	require.NoError(t, err)
	require.Len(t, types, 1)
	et := types[0]
	assert.Equal(t, RunEventName, et.Name)
	assert.Equal(t, []string{api.MCPEventDeliveryPoll, api.MCPEventDeliveryPush}, et.Delivery)
	var input struct {
		Properties struct {
			Types struct {
				Items struct {
					Enum []runstore.EventType `json:"enum"`
				} `json:"items"`
			} `json:"types"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(et.InputSchema, &input))
	assert.Equal(t, runEventTypes, input.Properties.Types.Items.Enum, "the schema names every run event type")
	var payload struct {
		Properties struct {
			Type struct {
				Enum []runstore.EventType `json:"enum"`
			} `json:"type"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(et.PayloadSchema, &payload))
	assert.Equal(t, runEventTypes, payload.Properties.Type.Enum)
}

func TestAdapterRegistersTheRunEvents(t *testing.T) {
	a, _ := runsAdapter(t)
	a.Register()
	t.Cleanup(func() { api.RegisterMCPEventSource(RunEventName, nil) })
	var names []string
	for _, s := range api.MCPEventSources() {
		types, _ := s.ListEventTypes(context.Background())
		for _, et := range types {
			names = append(names, et.Name)
		}
	}
	assert.Contains(t, names, RunEventName)
}
