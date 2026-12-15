package runstore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// limited is a queued run of workflow sdlc for owner, created at created.
func limited(owner string, created time.Time) *Run {
	run := newRun("org-a", "sdlc", StatusQueued, created)
	run.Limits = []Limit{{Key: "0:" + owner, Max: 2}}
	return run
}

// endRun claims a run as replica-a and ends it as completed.
func endRun(t *testing.T, s Store, run *Run, now time.Time) {
	t.Helper()
	ctx := context.Background()
	claimed, ok, err := s.ClaimRun(ctx, run.ID, "replica-a", now, time.Minute)
	require.NoError(t, err)
	require.True(t, ok, "run %s is claimable", run.ID)
	claimed.Status, claimed.EndedAt, claimed.LeaseOwner, claimed.LeaseUntil = StatusCompleted, at(now), "", nil
	_, err = s.Checkpoint(ctx, "replica-a", claimed, nil, nil)
	require.NoError(t, err)
}

func testAdmission(t *testing.T, s Store) {
	ctx := context.Background()
	first, second, third := limited("alice", t0), limited("alice", t0.Add(time.Second)), limited("alice", t0.Add(2*time.Second))
	bob := limited("bob", t0.Add(3*time.Second))
	third.WakeAt = at(t0.Add(time.Hour))
	for _, r := range []*Run{first, second, third, bob} {
		require.NoError(t, s.Create(ctx, r))
	}
	assert.Empty(t, first.Held)
	assert.Empty(t, bob.Held, "another key has room")
	assert.Equal(t, "concurrency alice 2/2", third.Held, "Create says why it holds a run")
	got, err := s.Get(ctx, third.ID)
	require.NoError(t, err)
	assert.Equal(t, "concurrency alice 2/2", got.Held)
	events, err := s.Events(ctx, EventFilter{RunID: third.ID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, EventHeld, events[0].Type)
	assert.JSONEq(t, `{"reason":"concurrency alice 2/2"}`, string(events[0].Data))

	_, ok, err := s.ClaimRun(ctx, third.ID, "replica-a", t0, time.Minute)
	require.NoError(t, err)
	assert.False(t, ok, "a held run is not claimed")
	claimed, err := s.Claim(ctx, "replica-b", t0.Add(time.Minute), time.Minute, 10, nil)
	require.NoError(t, err)
	assert.Len(t, claimed, 3, "every run but the held one is due")

	// The admitted runs end one after the other: the held run is admitted
	// by the first end, and a second held run waits for the next.
	fourth := limited("alice", t0.Add(4*time.Second))
	require.NoError(t, s.Create(ctx, fourth))
	assert.NotEmpty(t, fourth.Held)
	for _, c := range claimed {
		if c.Run.ID == first.ID {
			c.Run.Status, c.Run.EndedAt, c.Run.LeaseOwner, c.Run.LeaseUntil = StatusCompleted, at(t0.Add(time.Minute)), "", nil
			_, err := s.Checkpoint(ctx, "replica-b", c.Run, nil, nil)
			require.NoError(t, err)
		}
	}
	got, err = s.Get(ctx, third.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Held, "the oldest held run is admitted when a run ends")
	assert.Nil(t, got.WakeAt, "and is due at once")
	got, err = s.Get(ctx, fourth.ID)
	require.NoError(t, err)
	assert.Equal(t, "concurrency alice 2/2", got.Held, "the next one still waits")

	_, err = s.Update(ctx, second.ID, func(r *Run) ([]Event, error) {
		r.Status, r.EndedAt = StatusCancelled, at(t0.Add(2*time.Minute))
		return nil, nil
	})
	require.NoError(t, err)
	got, err = s.Get(ctx, fourth.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Held, "a run cancelled makes room as well")

	// A failed run retried is admitted again, or held.
	endRun(t, s, third, t0.Add(3*time.Minute))
	failed := limited("carol", t0)
	failed.Status, failed.EndedAt = StatusFailed, at(t0)
	require.NoError(t, s.Create(ctx, failed))
	for _, r := range []*Run{limited("carol", t0.Add(time.Second)), limited("carol", t0.Add(2*time.Second))} {
		require.NoError(t, s.Create(ctx, r))
	}
	retried, err := s.Update(ctx, failed.ID, func(r *Run) ([]Event, error) {
		r.Status, r.EndedAt, r.WakeAt = StatusQueued, nil, at(t0.Add(time.Hour))
		return nil, nil
	})
	require.NoError(t, err)
	assert.Equal(t, "concurrency carol 2/2", retried.Held)
}

func testClaimRun(t *testing.T, s Store) {
	ctx := context.Background()
	run := newRun("muster", "a", StatusQueued, t0)
	run.WakeAt = at(t0.Add(time.Minute))
	require.NoError(t, s.Create(ctx, run))
	started := Event{RunID: run.ID, Namespace: run.Namespace, Workflow: run.Workflow, Type: EventStarted, At: t0}
	claimed, ok, err := s.ClaimRun(ctx, run.ID, "replica-a", t0, time.Minute, started)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StatusRunning, claimed.Status)
	assert.Equal(t, "replica-a", claimed.LeaseOwner)
	assert.Nil(t, claimed.WakeAt)
	events, err := s.Events(ctx, EventFilter{RunID: run.ID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, EventStarted, events[0].Type)

	_, ok, err = s.ClaimRun(ctx, run.ID, "replica-b", t0, time.Minute)
	require.NoError(t, err)
	assert.False(t, ok, "a running run is not claimed again")
	_, ok, err = s.ClaimRun(ctx, "not-a-uuid", "replica-b", t0, time.Minute)
	require.NoError(t, err)
	assert.False(t, ok)
}
