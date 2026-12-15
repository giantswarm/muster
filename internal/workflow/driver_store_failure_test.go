package workflow

import (
	"context"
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
	"github.com/giantswarm/muster/v5/internal/workflow/runstore/pgtest"
)

// Runs survive a store that fails some writes and a replica that loses a
// run's lease, on the in-memory store and on Postgres (pgtest.DSNEnv).

// eachStore runs test on a new in-memory store and on a new Postgres
// database; the latter is skipped without pgtest.DSNEnv.
func eachStore(t *testing.T, test func(t *testing.T, store runstore.Store)) {
	t.Run("memory", func(t *testing.T) { test(t, runstore.NewMemory()) })
	t.Run("postgres", func(t *testing.T) {
		owner, _ := pgtest.Database(t, false)
		store, err := runstore.OpenPostgres(context.Background(), runstore.PostgresOptions{
			DSN: owner, Now: func() time.Time { return driverT0 },
		})
		require.NoError(t, err)
		t.Cleanup(store.Close)
		test(t, store)
	})
}

var errStoreDown = errors.New("connection refused")

// failingStore is a replica's view of a store that refuses the writes fail
// picks, as a database that went away for them; renewed hears of every
// renewal, nil for none.
type failingStore struct {
	runstore.Store
	fail    func(op string, id string, run *runstore.Run) bool
	renewed chan<- error
}

func (s *failingStore) Update(ctx context.Context, id string, change func(*runstore.Run) ([]runstore.Event, error)) (*runstore.Run, error) {
	if s.fail("update", id, nil) {
		return nil, errStoreDown
	}
	return s.Store.Update(ctx, id, change)
}

func (s *failingStore) Checkpoint(ctx context.Context, owner string, run *runstore.Run, steps []runstore.Step, events []runstore.Event) (bool, error) {
	if s.fail("checkpoint", run.ID, run) {
		return false, errStoreDown
	}
	return s.Store.Checkpoint(ctx, owner, run, steps, events)
}

func (s *failingStore) Renew(ctx context.Context, id, owner string, until time.Time) (cancel bool, err error) {
	if s.fail("renew", id, nil) {
		err = errStoreDown
	} else {
		cancel, err = s.Store.Renew(ctx, id, owner, until)
	}
	if s.renewed != nil {
		s.renewed <- err
	}
	return cancel, err
}

// failOnce fails the first write of op whose run matches.
func failOnce(op string, matches func(*runstore.Run) bool) func(string, string, *runstore.Run) bool {
	var failed atomic.Bool
	return func(called, _ string, run *runstore.Run) bool {
		return called == op && run != nil && matches(run) && failed.CompareAndSwap(false, true)
	}
}

func TestAChildsEndWakesItsParentWhenNoOtherWriteDoes(t *testing.T) {
	eachStore(t, func(t *testing.T, store runstore.Store) {
		clk, ctx := testingclock.NewFakeClock(driverT0), context.Background()
		var parentID atomic.Value
		parentID.Store("")
		cut := &failingStore{Store: store, fail: func(op, id string, _ *runstore.Run) bool {
			return op == "update" && id == parentID.Load()
		}}
		a := testReplica(t, store, clk, &recordingCaller{}, nil)
		b := testReplica(t, cut, clk, &recordingCaller{}, nil)
		withWorkflows(a, childOf())
		withWorkflows(b, childOf())

		run, end := a.start(ctx, parentOf(false), map[string]interface{}{"item": "1"})
		require.NotNil(t, end.suspended)
		parentID.Store(run.ID)
		b.claim(ctx)
		b.resumes.Wait()
		require.Equal(t, runstore.StatusCompleted, keptRun(t, store, end.suspended.wait.ChildRunID).Status,
			"the child ran on a replica that cannot update its parent")

		settle(t, a)
		assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, run.ID).Status, "the write of the child's end made its parent due")
	})
}

func TestAReplicaResumesItsOwnRunWhoseEndWasNotKept(t *testing.T) {
	eachStore(t, func(t *testing.T, store runstore.Store) {
		clk, ctx := testingclock.NewFakeClock(driverT0), context.Background()
		cut := &failingStore{Store: store, fail: failOnce("checkpoint", func(r *runstore.Run) bool { return r.Status.Ended() })}
		caller := &recordingCaller{}
		d := testReplica(t, cut, clk, caller, nil)

		run, _ := d.start(ctx, twoSteps(), nil)
		require.Equal(t, runstore.StatusRunning, keptRun(t, store, run.ID).Status, "the end was not kept")
		settle(t, d)
		require.Equal(t, runstore.StatusRunning, keptRun(t, store, run.ID).Status, "nothing takes the run while its lease lasts")

		clk.Step(defaultLease + time.Second)
		settle(t, d)
		assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, run.ID).Status, "the replica whose lease ran out claims the run again")
		assert.Equal(t, []string{"x_read@" + run.ID + "/first/1", "x_write@" + run.ID + "/second/1"}, caller.keys(),
			"it goes on from the last step it kept")
	})
}

func TestAReplicaResumesItsOwnRunWhoseWaitWasNotKept(t *testing.T) {
	eachStore(t, func(t *testing.T, store runstore.Store) {
		clk, ctx := testingclock.NewFakeClock(driverT0), context.Background()
		cut := &failingStore{Store: store, fail: failOnce("checkpoint", func(r *runstore.Run) bool { return r.Status == runstore.StatusWaiting })}
		d := testReplica(t, cut, clk, &recordingCaller{}, nil)
		wf := &api.Workflow{Name: "approval", Steps: []api.WorkflowStep{{ID: "approval", Wait: &api.WorkflowWait{Signal: "approve", Timeout: "24h"}}}}

		run, end := d.start(ctx, wf, nil)
		require.ErrorIs(t, end.err, errStore)
		require.Equal(t, runstore.StatusRunning, keptRun(t, store, run.ID).Status, "the wait was not kept")

		clk.Step(defaultLease + time.Second)
		settle(t, d)
		require.Equal(t, runstore.StatusWaiting, keptRun(t, store, run.ID).Status, "claimed again, the run waits")
		_, err := d.signal(ctx, &api.SignalWorkflowRunRequest{RunID: run.ID, Name: "approve"})
		require.NoError(t, err)
		settle(t, d)
		assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, run.ID).Status)
	})
}

// blockingWrite is a caller whose x_write runs until its context ends: it
// sends the run's ID on started, then why its context ended on cancelled.
func blockingWrite(t *testing.T) (caller *recordingCaller, started chan string, cancelled chan error) {
	started, cancelled = make(chan string, 1), make(chan error, 1)
	released := make(chan struct{})
	t.Cleanup(func() { close(released) })
	caller = &recordingCaller{respond: func(ctx context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool != "x_write" {
			return nil, nil
		}
		started <- runOf(ctx)
		select {
		case <-ctx.Done():
			cancelled <- context.Cause(ctx)
			return nil, ctx.Err()
		case <-released:
			return nil, errors.New("never cancelled")
		}
	}}
	return caller, started, cancelled
}

// cancelledCall is why the blocked call's context ended; the test fails
// when it does not end.
func cancelledCall(t *testing.T, cancelled <-chan error) error {
	t.Helper()
	select {
	case cause := <-cancelled:
		return cause
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the call in flight still runs after its replica lost the lease")
		return nil
	}
}

func TestALeaseThatRunsOutWhileTheStoreIsDownCancelsTheCallInFlight(t *testing.T) {
	eachStore(t, func(t *testing.T, store runstore.Store) {
		clk, ctx := testingclock.NewFakeClock(driverT0), context.Background()
		renewed := make(chan error, 1)
		down := &failingStore{Store: store, renewed: renewed, fail: func(op, _ string, _ *runstore.Run) bool { return op == "renew" }}
		callerA, started, cancelled := blockingWrite(t)
		a := testReplica(t, down, clk, callerA, nil)
		ends := make(chan runEnd, 1)
		go func() {
			_, end := a.start(ctx, twoSteps(), nil)
			ends <- end
		}()
		runID := <-started

		for range 2 {
			clk.Step(defaultLease / 3)
			require.ErrorIs(t, <-renewed, errStoreDown)
		}
		assert.ErrorIs(t, cancelledCall(t, cancelled), errLeaseGone, "the drive stops before its lease runs out")
		end := <-ends
		require.Error(t, end.err)
		assert.Contains(t, end.err.Error(), "its lease ran out while the run store did not answer")
		assert.Equal(t, []string{"x_read@" + runID + "/first/1", "x_write@" + runID + "/second/1"}, callerA.keys(),
			"the replica that resumes the run runs its cleanup")
		require.Equal(t, runstore.StatusRunning, keptRun(t, store, runID).Status)

		callerB := &recordingCaller{}
		b := testReplica(t, store, clk, callerB, map[string]bool{"x_write": true})
		clk.Step(defaultLease)
		b.claim(ctx)
		b.resumes.Wait()
		assert.Equal(t, []string{"x_write@" + runID + "/second/1"}, callerB.keys(), "the interrupted step runs once more, with its key")
		assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, runID).Status)
	})
}

func TestALeaseAnotherReplicaTookCancelsTheCallInFlight(t *testing.T) {
	eachStore(t, func(t *testing.T, store runstore.Store) {
		ctx := context.Background()
		clkA, clkB := testingclock.NewFakeClock(driverT0), testingclock.NewFakeClock(driverT0.Add(defaultLease+time.Second))
		callerA, started, cancelled := blockingWrite(t)
		a := testReplica(t, store, clkA, callerA, nil)
		ends := make(chan runEnd, 1)
		go func() {
			_, end := a.start(ctx, twoSteps(), nil)
			ends <- end
		}()
		runID := <-started

		// A stalled past its lease, as a replica whose renewals did not
		// reach the store; B claims the run.
		callerB := &recordingCaller{}
		b := testReplica(t, store, clkB, callerB, map[string]bool{"x_write": true})
		b.claim(ctx)
		b.resumes.Wait()
		require.Equal(t, []string{"x_write@" + runID + "/second/1"}, callerB.keys())
		require.Equal(t, runstore.StatusCompleted, keptRun(t, store, runID).Status)

		clkA.Step(defaultLease / 3)
		assert.ErrorIs(t, cancelledCall(t, cancelled), errLeaseGone, "A's next renewal finds the lease taken")
		end := <-ends
		require.Error(t, end.err)
		assert.Contains(t, end.err.Error(), "moved to another replica")
		assert.NotContains(t, callerA.keys(), "x_cleanup@"+runID+"/onFailure.cleanup/1")
		assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, runID).Status, "A wrote nothing over B's end")
	})
}

// storeClock is a store whose clock is clk.
type storeClock struct {
	runstore.Store
	clk *testingclock.FakeClock
}

func (s storeClock) Now(context.Context) (time.Time, error) { return s.clk.Now().UTC(), nil }

func TestReplicasTimeLeasesByTheStoresClock(t *testing.T) {
	eachStore(t, func(t *testing.T, store runstore.Store) {
		ctx := context.Background()
		clkA, clkB := testingclock.NewFakeClock(driverT0), testingclock.NewFakeClock(driverT0.Add(defaultLease+10*time.Second))
		shared := storeClock{Store: store, clk: clkA}
		release, started := make(chan struct{}), make(chan string, 1)
		callerA := &recordingCaller{respond: func(ctx context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
			if tool == "x_write" {
				started <- runOf(ctx)
				<-release
			}
			return nil, nil
		}}
		a := testReplica(t, shared, clkA, callerA, nil)
		callerB := &recordingCaller{}
		b := testReplica(t, shared, clkB, callerB, map[string]bool{"x_write": true})
		for _, d := range []*driver{a, b} {
			d.cfg.storeClock = true
			d.syncClock(ctx)
		}
		ends := make(chan runEnd, 1)
		go func() {
			_, end := a.start(ctx, twoSteps(), nil)
			ends <- end
		}()
		runID := <-started

		b.claim(ctx)
		b.resumes.Wait()
		close(release)
		end := <-ends
		require.NoError(t, end.err, "A kept its lease")
		assert.Empty(t, callerB.keys(), "B, whose clock is ahead by more than a lease, did not take a run whose lease lasts")
		assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, runID).Status)
	})
}
