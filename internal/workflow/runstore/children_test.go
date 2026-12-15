package runstore

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// running is a run created running under lease.
func running(t *testing.T, s Store, workflow, parentID, lease string) *Run {
	t.Helper()
	run := newRun("muster", workflow, StatusRunning, t0)
	run.ParentID, run.StartedAt, run.LeaseOwner, run.LeaseUntil = parentID, at(t0), lease, at(t0.Add(time.Minute))
	require.NoError(t, s.Create(context.Background(), run))
	return run
}

// waitFor checkpoints run, which lease holds, waiting for child with no
// wake time.
func waitFor(t *testing.T, s Store, run *Run, lease, child string) {
	t.Helper()
	run.Status, run.AwaitedChild, run.WakeAt, run.LeaseOwner, run.LeaseUntil = StatusWaiting, child, nil, "", nil
	_, err := s.Checkpoint(context.Background(), lease, run, nil, nil)
	require.NoError(t, err)
}

// end checkpoints run, which lease holds, as completed at when.
func end(t *testing.T, s Store, run *Run, lease string, when time.Time) {
	t.Helper()
	run.Status, run.EndedAt, run.LeaseOwner, run.LeaseUntil = StatusCompleted, &when, "", nil
	_, err := s.Checkpoint(context.Background(), lease, run, nil, nil)
	require.NoError(t, err)
}

func testChildEndWakesItsParent(t *testing.T, s Store) {
	ctx := context.Background()
	parent := running(t, s, "parent", "", "p")
	child := running(t, s, "child", parent.ID, "c")

	waitFor(t, s, parent, "p", child.ID)
	kept, err := s.Get(ctx, parent.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusWaiting, kept.Status)
	assert.Equal(t, child.ID, kept.AwaitedChild)
	assert.Nil(t, kept.WakeAt, "a parent whose child still runs waits")

	end(t, s, child, "c", t0.Add(5*time.Second))
	kept, err = s.Get(ctx, parent.ID)
	require.NoError(t, err)
	require.NotNil(t, kept.WakeAt, "the child's end made its parent due in the same write")
	assert.Equal(t, t0.Add(5*time.Second), *kept.WakeAt)

	claimed, err := s.Claim(ctx, "p2", t0.Add(6*time.Second), time.Minute, 10, nil)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	assert.Equal(t, parent.ID, claimed[0].Run.ID)
	assert.Empty(t, claimed[0].Run.AwaitedChild, "a claimed run awaits nothing")

	// A child cancelled while queued ends through Update.
	second := newRun("muster", "child", StatusQueued, t0)
	second.ParentID = parent.ID
	require.NoError(t, s.Create(ctx, second))
	waitFor(t, s, claimed[0].Run, "p2", second.ID)
	_, err = s.Update(ctx, second.ID, func(r *Run) ([]Event, error) {
		r.Status, r.EndedAt = StatusCancelled, at(t0.Add(7*time.Second))
		return nil, nil
	})
	require.NoError(t, err)
	kept, err = s.Get(ctx, parent.ID)
	require.NoError(t, err)
	require.NotNil(t, kept.WakeAt, "a child cancelled by Update makes its parent due too")
	assert.Equal(t, t0.Add(7*time.Second), *kept.WakeAt)

	// A parent that starts to wait for a child that already ended -- the
	// child's end found it running and woke nothing -- is due at once.
	late := running(t, s, "late-parent", "", "q")
	done := running(t, s, "child", late.ID, "d")
	end(t, s, done, "d", t0.Add(8*time.Second))
	waitFor(t, s, late, "q", done.ID)
	kept, err = s.Get(ctx, late.ID)
	require.NoError(t, err)
	require.NotNil(t, kept.WakeAt)
	assert.Equal(t, t0.Add(8*time.Second), *kept.WakeAt)
}

func testNow(t *testing.T, s Store) {
	before := time.Now().Add(-time.Minute)
	now, err := s.Now(context.Background())
	require.NoError(t, err)
	assert.True(t, now.After(before) && now.Before(time.Now().Add(time.Minute)), "the store's clock is the time: %s", now)
	assert.Equal(t, time.UTC, now.Location())
}

// TestPostgresChildEndNeverMissesItsParentsWait races a parent that starts
// to wait for its child against the child's end: whichever commits first,
// the parent is due once both did.
func TestPostgresChildEndNeverMissesItsParentsWait(t *testing.T) {
	s := openTestPostgres(t, false)
	ctx := context.Background()
	for i := 0; i < 50; i++ {
		parent := running(t, s, "parent", "", "p")
		child := running(t, s, "child", parent.ID, "c")
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			waitFor(t, s, parent, "p", child.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			end(t, s, child, "c", t0.Add(time.Second))
		}()
		close(start)
		wg.Wait()
		kept, err := s.Get(ctx, parent.ID)
		require.NoError(t, err)
		require.NotNil(t, kept.WakeAt, "round %d: the parent waits for a child that ended", i)
	}
}
