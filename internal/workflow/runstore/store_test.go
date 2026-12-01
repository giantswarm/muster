package runstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// t0 is the instant the tests' runs are created around.
var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// newRun is a run of workflow in namespace created at created.
func newRun(namespace, workflow string, status Status, created time.Time) *Run {
	return &Run{
		ID:        uuid.NewString(),
		Namespace: namespace,
		Workflow:  workflow,
		Spec:      json.RawMessage(`{"name":"` + workflow + `"}`),
		Status:    status,
		Input:     json.RawMessage(`{"a":1}`),
		Starter:   Starter{Kind: StarterPerson, Subject: "alice", SessionID: "s1"},
		CreatedAt: created,
	}
}

func at(t time.Time) *time.Time { return &t }

// assertSameRun compares runs with their JSON payloads compared as JSON: a
// database may store them differently formatted.
func assertSameRun(t *testing.T, want, got *Run) {
	t.Helper()
	w, g := want.Clone(), got.Clone()
	for _, pair := range [][2]*json.RawMessage{{&w.Spec, &g.Spec}, {&w.Input, &g.Input}, {&w.Result, &g.Result}, {&w.State, &g.State}} {
		if *pair[0] != nil || *pair[1] != nil {
			assert.JSONEq(t, string(*pair[0]), string(*pair[1]))
		}
		*pair[0], *pair[1] = nil, nil
	}
	assert.Equal(t, w, g)
}

// testStore runs the behaviour every Store shares against a fresh store.
func testStore(t *testing.T, open func(t *testing.T) Store) {
	t.Run("CreateAndGet", func(t *testing.T) { testCreateAndGet(t, open(t)) })
	t.Run("List", func(t *testing.T) { testList(t, open(t)) })
	t.Run("CheckpointIsFenced", func(t *testing.T) { testCheckpoint(t, open(t)) })
	t.Run("Claim", func(t *testing.T) { testClaim(t, open(t)) })
	t.Run("Update", func(t *testing.T) { testUpdate(t, open(t)) })
	t.Run("Events", func(t *testing.T) { testEvents(t, open(t)) })
	t.Run("OpenCounts", func(t *testing.T) { testOpenCounts(t, open(t)) })
	t.Run("Prune", func(t *testing.T) { testPrune(t, open(t)) })
}

func testCreateAndGet(t *testing.T, s Store) {
	ctx := context.Background()
	run := newRun("muster", "deploy", StatusRunning, t0)
	run.Subject, run.ParentID = "issue-1", uuid.NewString()
	run.StartedAt, run.LeaseOwner, run.LeaseUntil = at(t0), "replica-a", at(t0.Add(time.Minute))
	run.State = json.RawMessage(`{"next":1}`)
	require.NoError(t, s.Create(ctx, run, Event{RunID: run.ID, Namespace: "muster", Workflow: "deploy", Type: EventStarted, At: t0}))

	got, err := s.Get(ctx, run.ID)
	require.NoError(t, err)
	assertSameRun(t, run, got)

	_, err = s.Get(ctx, uuid.NewString())
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = s.Get(ctx, "not-a-uuid")
	assert.ErrorIs(t, err, ErrNotFound)
}

func testList(t *testing.T, s Store) {
	ctx := context.Background()
	var ids []string
	for i := 0; i < 5; i++ {
		run := newRun("muster", "deploy", StatusCompleted, t0.Add(time.Duration(i)*time.Second))
		require.NoError(t, s.Create(ctx, run))
		ids = append([]string{run.ID}, ids...) // newest first
	}
	other := newRun("org-a", "deploy", StatusFailed, t0)
	other.Subject = "issue-7"
	other.Starter = Starter{Kind: StarterPrincipal, Subject: "client:org-a", Namespace: "org-a"}
	require.NoError(t, s.Create(ctx, other))

	var listed []string
	opts := ListOptions{Namespaces: []string{"muster"}, Limit: 2}
	for {
		page, err := s.List(ctx, opts)
		require.NoError(t, err)
		for _, r := range page.Runs {
			listed = append(listed, r.ID)
			assert.Nil(t, r.Spec, "a page carries no payloads")
			assert.Nil(t, r.Input)
		}
		if page.Next == "" {
			break
		}
		opts.After = page.Next
	}
	assert.Equal(t, ids, listed)

	page, err := s.List(ctx, ListOptions{Namespaces: []string{"elsewhere"}, StartedBy: "client:org-a"})
	require.NoError(t, err)
	require.Len(t, page.Runs, 1, "the runs a caller started are visible in any namespace")
	assert.Equal(t, other.ID, page.Runs[0].ID)

	for name, opts := range map[string]ListOptions{
		"status":   {Namespaces: []string{"muster", "org-a"}, Status: StatusFailed},
		"subject":  {Namespaces: []string{"muster", "org-a"}, Subject: "issue-7"},
		"workflow": {Namespaces: []string{"org-a"}, Workflow: "deploy"},
	} {
		page, err := s.List(ctx, opts)
		require.NoError(t, err, name)
		require.Len(t, page.Runs, 1, name)
		assert.Equal(t, other.ID, page.Runs[0].ID, name)
	}

	page, err = s.List(ctx, ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, page.Runs, "no namespace, no runs")

	_, err = s.List(ctx, ListOptions{Namespaces: []string{"muster"}, After: "%%%"})
	assert.ErrorIs(t, err, ErrInvalidCursor)
}

func testCheckpoint(t *testing.T, s Store) {
	ctx := context.Background()
	run := newRun("muster", "deploy", StatusRunning, t0)
	run.StartedAt, run.LeaseOwner, run.LeaseUntil = at(t0), "replica-a", at(t0.Add(time.Minute))
	require.NoError(t, s.Create(ctx, run))

	run.State = json.RawMessage(`{"next":1}`)
	step := Step{RunID: run.ID, Seq: 1, StepID: "one", Tool: "x_list", Status: "completed", Attempt: 1,
		StartedAt: at(t0), EndedAt: at(t0.Add(time.Second)), Input: json.RawMessage(`{"q":1}`),
		Result: json.RawMessage(`{"items":[]}`), StoredAs: "one"}
	cancel, err := s.Checkpoint(ctx, "replica-a", run, []Step{step}, nil)
	require.NoError(t, err)
	assert.False(t, cancel)

	_, err = s.Checkpoint(ctx, "replica-b", run, nil, nil)
	assert.ErrorIs(t, err, ErrLeaseLost, "only the lease holder checkpoints")

	_, err = s.Update(ctx, run.ID, func(r *Run) ([]Event, error) {
		r.CancelRequested = true
		return nil, nil
	})
	require.NoError(t, err)
	cancel, err = s.Renew(ctx, run.ID, "replica-a", t0.Add(2*time.Minute))
	require.NoError(t, err)
	assert.True(t, cancel, "renewing reports the cancel request")
	_, err = s.Renew(ctx, run.ID, "replica-b", t0.Add(2*time.Minute))
	assert.ErrorIs(t, err, ErrLeaseLost)

	run.Status, run.EndedAt, run.Result = StatusCompleted, at(t0.Add(3*time.Second)), json.RawMessage(`{"ok":true}`)
	cancel, err = s.Checkpoint(ctx, "replica-a", run, nil, []Event{{RunID: run.ID, Namespace: "muster", Workflow: "deploy", Type: EventCompleted, At: t0}})
	require.NoError(t, err)
	assert.True(t, cancel, "a checkpoint keeps the cancel request")

	got, err := s.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusCompleted, got.Status)
	assert.True(t, got.CancelRequested)
	assert.JSONEq(t, `{"ok":true}`, string(got.Result))
	assert.Equal(t, *run.LeaseUntil, *got.LeaseUntil, "a checkpoint writes the lease it is given")

	steps, err := s.Steps(ctx, run.ID)
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.JSONEq(t, string(step.Input), string(steps[0].Input))
	assert.JSONEq(t, string(step.Result), string(steps[0].Result))
	step.Input, step.Result, steps[0].Input, steps[0].Result = nil, nil, nil, nil
	assert.Equal(t, step, steps[0])
}

func testClaim(t *testing.T, s Store) {
	ctx := context.Background()
	queued := newRun("muster", "a", StatusQueued, t0)
	waiting := newRun("muster", "b", StatusWaiting, t0)
	waiting.WakeAt = at(t0.Add(time.Minute))
	stuck := newRun("muster", "c", StatusRunning, t0)
	stuck.StartedAt, stuck.LeaseOwner, stuck.LeaseUntil = at(t0), "gone", at(t0.Add(30*time.Second))
	live := newRun("muster", "d", StatusRunning, t0)
	live.StartedAt, live.LeaseOwner, live.LeaseUntil = at(t0), "alive", at(t0.Add(time.Hour))
	forever := newRun("muster", "e", StatusWaiting, t0)
	done := newRun("muster", "f", StatusCompleted, t0)
	for _, r := range []*Run{queued, waiting, stuck, live, forever, done} {
		require.NoError(t, s.Create(ctx, r))
	}

	claimed, err := s.Claim(ctx, "replica-a", t0.Add(10*time.Second), 30*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	assert.Equal(t, queued.ID, claimed[0].Run.ID)
	assert.Equal(t, StatusQueued, claimed[0].Was)
	assert.Equal(t, StatusRunning, claimed[0].Run.Status)
	assert.Equal(t, "replica-a", claimed[0].Run.LeaseOwner)
	assert.Equal(t, t0.Add(10*time.Second), *claimed[0].Run.StartedAt)

	claimed, err = s.Claim(ctx, "replica-b", t0.Add(2*time.Minute), 30*time.Second, 10)
	require.NoError(t, err)
	got := map[string]Status{}
	for _, c := range claimed {
		got[c.Run.ID] = c.Was
		assert.Equal(t, "replica-b", c.Run.LeaseOwner)
		assert.Nil(t, c.Run.WakeAt)
	}
	assert.Equal(t, map[string]Status{waiting.ID: StatusWaiting, stuck.ID: StatusRunning, queued.ID: StatusRunning}, got,
		"due: a wake time passed and expired leases, the first claim's included")

	again, err := s.Claim(ctx, "replica-c", t0.Add(2*time.Minute), 30*time.Second, 10)
	require.NoError(t, err)
	assert.Empty(t, again, "a claimed run is not due again while its lease lasts")

	own, err := s.Claim(ctx, "replica-b", t0.Add(10*time.Minute), 30*time.Second, 10)
	require.NoError(t, err)
	assert.Empty(t, own, "a replica never claims a run it holds the lease of: it still drives it")
}

func testUpdate(t *testing.T, s Store) {
	ctx := context.Background()
	run := newRun("muster", "deploy", StatusFailed, t0)
	run.Error = "boom"
	require.NoError(t, s.Create(ctx, run))

	refused := errors.New("not failed")
	_, err := s.Update(ctx, run.ID, func(r *Run) ([]Event, error) {
		r.Status = StatusCompleted
		return nil, refused
	})
	assert.Equal(t, refused, err, "the change's own error comes back as it is")
	got, err := s.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusFailed, got.Status, "a refused change changes nothing")

	updated, err := s.Update(ctx, run.ID, func(r *Run) ([]Event, error) {
		r.Status, r.Error, r.WakeAt = StatusQueued, "", at(t0)
		r.Starter.SessionID = "s2"
		return []Event{{RunID: r.ID, Namespace: r.Namespace, Workflow: r.Workflow, Type: EventResumed, At: t0}}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, StatusQueued, updated.Status)
	got, err = s.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, "s2", got.Starter.SessionID, "an update keeps the starter it is given")
	events, err := s.Events(ctx, EventFilter{RunID: run.ID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, EventResumed, events[0].Type)

	_, err = s.Update(ctx, uuid.NewString(), func(*Run) ([]Event, error) { return nil, nil })
	assert.ErrorIs(t, err, ErrNotFound)
}

func testEvents(t *testing.T, s Store) {
	ctx := context.Background()
	a := newRun("muster", "a", StatusRunning, t0)
	b := newRun("org", "b", StatusRunning, t0)
	ev := func(r *Run, typ EventType) Event {
		return Event{RunID: r.ID, Namespace: r.Namespace, Workflow: r.Workflow, Type: typ, At: t0, Data: json.RawMessage(`{"n":1}`)}
	}
	require.NoError(t, s.Create(ctx, a, ev(a, EventStarted)))
	require.NoError(t, s.Create(ctx, b, ev(b, EventStarted)))
	_, err := s.Update(ctx, a.ID, func(*Run) ([]Event, error) { return []Event{ev(a, EventCompleted)}, nil })
	require.NoError(t, err)

	all, err := s.Events(ctx, EventFilter{})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Less(t, all[0].Seq, all[1].Seq)
	assert.Less(t, all[1].Seq, all[2].Seq)
	assert.JSONEq(t, `{"n":1}`, string(all[0].Data))

	after, err := s.Events(ctx, EventFilter{AfterSeq: all[0].Seq})
	require.NoError(t, err)
	assert.Len(t, after, 2)
	limited, err := s.Events(ctx, EventFilter{Limit: 1})
	require.NoError(t, err)
	assert.Len(t, limited, 1)

	for name, filter := range map[string]EventFilter{
		"namespace": {Namespaces: []string{"org"}},
		"workflow":  {Workflow: "b"},
		"run":       {RunID: b.ID},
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
}

func testOpenCounts(t *testing.T, s Store) {
	ctx := context.Background()
	for _, r := range []*Run{
		newRun("muster", "a", StatusQueued, t0), newRun("muster", "a", StatusQueued, t0),
		newRun("muster", "a", StatusWaiting, t0), newRun("muster", "a", StatusCompleted, t0),
	} {
		require.NoError(t, s.Create(ctx, r))
	}
	counts, err := s.OpenCounts(ctx)
	require.NoError(t, err)
	got := map[Status]int64{}
	for _, c := range counts {
		got[c.Status] = c.Count
	}
	assert.Equal(t, map[Status]int64{StatusQueued: 2, StatusWaiting: 1}, got)
}

func testPrune(t *testing.T, s Store) {
	ctx := context.Background()
	old := newRun("muster", "a", StatusCompleted, t0)
	old.EndedAt = at(t0.Add(time.Minute))
	recent := newRun("muster", "a", StatusFailed, t0)
	recent.EndedAt = at(t0.Add(48 * time.Hour))
	open := newRun("muster", "a", StatusWaiting, t0)
	for _, r := range []*Run{old, recent, open} {
		require.NoError(t, s.Create(ctx, r, Event{RunID: r.ID, Namespace: r.Namespace, Workflow: r.Workflow, Type: EventStarted, At: t0}))
	}
	deleted, err := s.Prune(ctx, t0.Add(24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	_, err = s.Get(ctx, old.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	for _, r := range []*Run{recent, open} {
		_, err := s.Get(ctx, r.ID)
		assert.NoError(t, err, "an open run and one that ended after the cutoff stay")
	}
}

func TestMemoryStore(t *testing.T) {
	testStore(t, func(*testing.T) Store { return NewMemory() })
}

func TestMemoryPruneKeepsAtMostMaxEndedRuns(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	m.maxEnded = 2
	var ids []string
	for i := 0; i < 4; i++ {
		r := newRun("muster", "a", StatusCompleted, t0)
		r.EndedAt = at(t0.Add(time.Duration(i) * time.Minute))
		require.NoError(t, m.Create(ctx, r))
		ids = append(ids, r.ID)
	}
	require.NoError(t, m.Create(ctx, newRun("muster", "a", StatusRunning, t0)))
	deleted, err := m.Prune(ctx, t0.Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	for i, id := range ids {
		_, err := m.Get(ctx, id)
		if i < 2 {
			assert.ErrorIs(t, err, ErrNotFound, "the oldest ended runs go first")
		} else {
			assert.NoError(t, err)
		}
	}
}

func TestCap(t *testing.T) {
	small, truncated := Cap(map[string]int{"a": 1})
	assert.False(t, truncated)
	assert.JSONEq(t, `{"a":1}`, string(small))

	big, truncated := Cap(strings.Repeat("x", MaxPayloadBytes))
	assert.True(t, truncated)
	assert.Equal(t, fmt.Sprintf("%q", TruncationMarker), string(big))

	none, truncated := Cap(nil)
	assert.Nil(t, none)
	assert.False(t, truncated)
}

func TestStatus(t *testing.T) {
	for _, s := range Statuses {
		assert.True(t, s.Valid())
	}
	assert.False(t, Status("inprogress").Valid())
	assert.True(t, StatusCancelled.Ended())
	assert.False(t, StatusWaiting.Ended())
}
