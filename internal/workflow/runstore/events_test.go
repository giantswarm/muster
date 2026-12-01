package runstore

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// eventOf is an event of r.
func eventOf(r *Run, typ EventType, when time.Time) Event {
	return Event{RunID: r.ID, Namespace: r.Namespace, Workflow: r.Workflow, Type: typ, At: when, Data: json.RawMessage(`{"n":1}`)}
}

func testEvents(t *testing.T, s Store) {
	ctx := context.Background()
	a := newRun("muster", "a", StatusRunning, t0)
	a.Subject, a.ParentID = "issue-1", uuid.NewString()
	b := newRun("org", "b", StatusRunning, t0)
	require.NoError(t, s.Create(ctx, a, eventOf(a, EventStarted, t0)))
	require.NoError(t, s.Create(ctx, b, eventOf(b, EventStarted, t0.Add(time.Minute))))
	_, err := s.Update(ctx, a.ID, func(*Run) ([]Event, error) { return []Event{eventOf(a, EventCompleted, t0.Add(2*time.Minute))}, nil })
	require.NoError(t, err)

	all, err := s.Events(ctx, EventFilter{})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.True(t, all[0].Position().Before(all[1].Position()))
	assert.True(t, all[1].Position().Before(all[2].Position()))
	assert.Less(t, all[0].Seq, all[1].Seq)
	assert.JSONEq(t, `{"n":1}`, string(all[0].Data))
	assert.Equal(t, "issue-1", all[0].Subject, "an event carries its run's subject")
	assert.Equal(t, a.ParentID, all[0].ParentID, "and its parent")

	after, err := s.Events(ctx, EventFilter{After: all[0].Position()})
	require.NoError(t, err)
	assert.Len(t, after, 2)
	upto, err := s.Events(ctx, EventFilter{Upto: all[1].Position()})
	require.NoError(t, err)
	assert.Len(t, upto, 2, "Upto is the last position read")
	limited, err := s.Events(ctx, EventFilter{Limit: 1})
	require.NoError(t, err)
	assert.Len(t, limited, 1)

	for name, filter := range map[string]EventFilter{
		"namespaces": {Namespaces: []string{"org"}},
		"namespace":  {Namespace: "org"},
		"workflow":   {Workflow: "b"},
		"run":        {RunID: b.ID},
		"since":      {Since: t0.Add(time.Minute), Types: []EventType{EventStarted}},
	} {
		events, err := s.Events(ctx, filter)
		require.NoError(t, err, name)
		require.Len(t, events, 1, name)
		assert.Equal(t, b.ID, events[0].RunID, name)
	}
	completed, err := s.Events(ctx, EventFilter{Types: []EventType{EventCompleted}})
	require.NoError(t, err)
	require.Len(t, completed, 1)
	assert.Equal(t, a.ID, completed[0].RunID)
	about, err := s.Events(ctx, EventFilter{Subject: "issue-1"})
	require.NoError(t, err)
	assert.Len(t, about, 2)
	ofRun, err := s.Events(ctx, EventFilter{RunID: a.ID, AfterSeq: all[0].Seq})
	require.NoError(t, err)
	require.Len(t, ofRun, 1, "a run's events after a seq")
	assert.Equal(t, EventCompleted, ofRun[0].Type)
	none, err := s.Events(ctx, EventFilter{RunID: "not-a-uuid"})
	require.NoError(t, err)
	assert.Empty(t, none)
}

// testEventVisibility selects events as a list selects runs: the runs of
// the caller's namespaces and the runs the caller started.
func testEventVisibility(t *testing.T, s Store) {
	ctx := context.Background()
	mine := newRun("org", "a", StatusRunning, t0)
	mine.Starter.Subject = "bob"
	theirs := newRun("org", "a", StatusRunning, t0)
	shared := newRun("muster", "a", StatusRunning, t0)
	for _, r := range []*Run{mine, theirs, shared} {
		require.NoError(t, s.Create(ctx, r, eventOf(r, EventStarted, t0)))
	}
	runsOf := func(filter EventFilter) []string {
		events, err := s.Events(ctx, filter)
		require.NoError(t, err)
		ids := []string{}
		for _, e := range events {
			ids = append(ids, e.RunID)
		}
		return ids
	}
	assert.ElementsMatch(t, []string{mine.ID, shared.ID}, runsOf(EventFilter{Namespaces: []string{"muster"}, StartedBy: "bob"}))
	assert.ElementsMatch(t, []string{mine.ID}, runsOf(EventFilter{StartedBy: "bob"}))
	assert.ElementsMatch(t, []string{mine.ID}, runsOf(EventFilter{Namespaces: []string{"muster"}, StartedBy: "bob", Namespace: "org"}),
		"a namespace narrows down to what the caller sees there")
	assert.Len(t, runsOf(EventFilter{}), 3, "an unrestricted reader reads every run's events")
}

// testEventBounds follows the events from the head and learns of the
// events retention deleted.
func testEventBounds(t *testing.T, s Store) {
	ctx := context.Background()
	old := newRun("muster", "a", StatusCompleted, t0)
	old.EndedAt = at(t0.Add(time.Minute))
	require.NoError(t, s.Create(ctx, old, eventOf(old, EventStarted, t0), eventOf(old, EventCompleted, t0)))

	bounds, err := s.EventBounds(ctx)
	require.NoError(t, err)
	assert.True(t, bounds.Pruned.IsZero(), "nothing was pruned yet")
	all, err := s.Events(ctx, EventFilter{})
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.False(t, bounds.Head.Before(all[1].Position()), "the head is at or after every event appended")
	from, err := s.Events(ctx, EventFilter{After: bounds.Head})
	require.NoError(t, err)
	assert.Empty(t, from, "nothing comes after the head")

	open := newRun("muster", "a", StatusWaiting, t0)
	require.NoError(t, s.Create(ctx, open, eventOf(open, EventStarted, t0)))
	later, err := s.Events(ctx, EventFilter{After: bounds.Head})
	require.NoError(t, err)
	require.Len(t, later, 1, "an event appended after the head comes after it")
	assert.Equal(t, open.ID, later[0].RunID)
	capped, err := s.Events(ctx, EventFilter{Upto: bounds.Head})
	require.NoError(t, err)
	assert.Len(t, capped, 2, "a read up to a head leaves out what came after it")

	_, err = s.Prune(ctx, t0.Add(time.Hour))
	require.NoError(t, err)
	pruned, err := s.EventBounds(ctx)
	require.NoError(t, err)
	assert.Equal(t, all[1].Position(), pruned.Pruned, "the pruned position is the newest deleted event's")
	kept, err := s.Events(ctx, EventFilter{})
	require.NoError(t, err)
	require.Len(t, kept, 1, "a deleted run's events are no longer read")
	assert.Equal(t, open.ID, kept[0].RunID)
}

func TestEventPosition(t *testing.T) {
	for _, p := range []EventPosition{{}, {Seq: 42}, {Xid: 7, Seq: 3}} {
		got, err := ParseEventPosition(p.String())
		require.NoError(t, err, p.String())
		assert.Equal(t, p, got)
	}
	assert.Equal(t, "42", EventPosition{Seq: 42}.String(), "a position without a transaction is its seq")
	assert.Equal(t, "7.3", EventPosition{Xid: 7, Seq: 3}.String())
	for _, bad := range []string{"", "x", "1.x", "x.1", "-1", "1.2.3"} {
		_, err := ParseEventPosition(bad)
		assert.ErrorIs(t, err, ErrInvalidCursor, bad)
	}
	assert.True(t, EventPosition{Xid: 1, Seq: 9}.Before(EventPosition{Xid: 2, Seq: 1}), "the transaction orders first")
	assert.True(t, EventPosition{Xid: 1, Seq: 1}.Before(EventPosition{Xid: 1, Seq: 2}))
	assert.False(t, EventPosition{Seq: 1}.Before(EventPosition{Seq: 1}))
	assert.True(t, EventPosition{}.IsZero())
}

func TestObservedSeesWhatWritesAppended(t *testing.T) {
	ctx := context.Background()
	var seen []EventType
	s := Observed(NewMemory(), func(events []Event) {
		for _, e := range events {
			seen = append(seen, e.Type)
		}
	})
	run := newRun("muster", "a", StatusRunning, t0)
	run.LeaseOwner = "r1"
	require.NoError(t, s.Create(ctx, run, eventOf(run, EventStarted, t0)))
	_, err := s.Checkpoint(ctx, "r1", run, nil, []Event{eventOf(run, EventWaiting, t0)})
	require.NoError(t, err)
	_, err = s.Checkpoint(ctx, "r2", run, nil, []Event{eventOf(run, EventFailed, t0)})
	require.ErrorIs(t, err, ErrLeaseLost)
	_, err = s.Update(ctx, run.ID, func(*Run) ([]Event, error) { return []Event{eventOf(run, EventCancelled, t0)}, nil })
	require.NoError(t, err)
	_, err = s.Update(ctx, run.ID, func(*Run) ([]Event, error) { return nil, nil })
	require.NoError(t, err)
	require.Error(t, s.Create(ctx, run, eventOf(run, EventStarted, t0)), "a run that exists is not created again")
	assert.Equal(t, []EventType{EventStarted, EventWaiting, EventCancelled}, seen, "only what a write appended, once it succeeded")
}
