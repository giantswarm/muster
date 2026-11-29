package leader

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	clocktesting "k8s.io/utils/clock/testing"
)

var t0 = time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)

// stubLock is a resource lock whose writes succeed unless failing is set.
type stubLock struct {
	resourcelock.Interface
	identity string
	failing  bool
	writes   int
}

func (l *stubLock) Identity() string { return l.identity }

func (l *stubLock) Create(context.Context, resourcelock.LeaderElectionRecord) error {
	return l.write()
}

func (l *stubLock) Update(context.Context, resourcelock.LeaderElectionRecord) error {
	return l.write()
}

func (l *stubLock) write() error {
	l.writes++
	if l.failing {
		return errors.New("the API server is unreachable")
	}
	return nil
}

func TestFenceRefusesAFollower(t *testing.T) {
	f := newFence(clocktesting.NewFakePassiveClock(t0), 10*time.Second, nil)
	assert.ErrorIs(t, f.Check(), ErrNotLeader)
	assert.False(t, f.open())
	_, leading := f.Term()
	assert.False(t, leading)
}

func TestFenceClosesRenewDeadlineAfterTheLastAcceptedRenewal(t *testing.T) {
	c := clocktesting.NewFakePassiveClock(t0)
	var refusals []error
	f := newFence(c, 10*time.Second, func(err error) { refusals = append(refusals, err) })
	lock := &fencedLock{Interface: &stubLock{identity: "replica-0"}, fence: f}

	require.NoError(t, lock.Create(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "replica-0", LeaderTransitions: 0}))
	f.setLeading(true)
	require.NoError(t, f.Check())

	c.SetTime(t0.Add(9 * time.Second))
	require.NoError(t, f.Check(), "still within the window")
	require.NoError(t, lock.Update(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "replica-0", LeaderTransitions: 0}))

	c.SetTime(t0.Add(18 * time.Second))
	require.NoError(t, f.Check(), "the renewal at 9s moved the window to 19s")

	c.SetTime(t0.Add(19 * time.Second))
	err := f.Check()
	require.ErrorIs(t, err, ErrFenced)
	assert.Contains(t, err.Error(), "accepted 10s ago")
	assert.False(t, f.open())
	require.Len(t, refusals, 1)
	assert.ErrorIs(t, refusals[0], ErrFenced)
}

func TestFenceIgnoresRefusedAndForeignWrites(t *testing.T) {
	c := clocktesting.NewFakePassiveClock(t0)
	f := newFence(c, 10*time.Second, nil)
	stub := &stubLock{identity: "replica-0"}
	lock := &fencedLock{Interface: stub, fence: f}
	require.NoError(t, lock.Update(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "replica-0", LeaderTransitions: 3}))
	f.setLeading(true)

	c.SetTime(t0.Add(5 * time.Second))
	stub.failing = true
	require.Error(t, lock.Update(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "replica-0"}))
	stub.failing = false
	// Releasing the Lease writes an empty holder: no renewal of ours.
	require.NoError(t, lock.Update(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: ""}))

	c.SetTime(t0.Add(10 * time.Second))
	assert.ErrorIs(t, f.Check(), ErrFenced, "only the write at 0s counts")
	term, leading := f.Term()
	assert.Equal(t, 3, term)
	assert.True(t, leading)
}

func TestFenceKeepsTheLatestRenewal(t *testing.T) {
	c := clocktesting.NewFakePassiveClock(t0)
	f := newFence(c, 10*time.Second, nil)
	f.renewed(t0.Add(5*time.Second), 1)
	f.renewed(t0, 0) // an older write that returned late
	f.setLeading(true)
	c.SetTime(t0.Add(14 * time.Second))
	require.NoError(t, f.Check())
	term, _ := f.Term()
	assert.Equal(t, 1, term)
}

func TestFenceForgetsTheRenewalWhenItStopsLeading(t *testing.T) {
	c := clocktesting.NewFakePassiveClock(t0)
	f := newFence(c, 10*time.Second, nil)
	f.renewed(t0, 0)
	f.setLeading(true)
	f.setLeading(false)
	f.setLeading(true)
	assert.ErrorIs(t, f.Check(), ErrFenced, "a new term needs a renewal of its own")
}
