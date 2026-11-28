package clock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTrackOnTheSystemTimeIsANoop(t *testing.T) {
	useSystemTimeForTest(t)
	done := Track("reconcile")
	done()
	done()
	unregister := RegisterBusyProbe("queue", func() (bool, string) {
		t.Error("production never calls a busy probe")
		return true, ""
	})
	unregister()
}

// TestIdleAsksTheBusyProbes: a probe answering busy keeps the process busy,
// named with its reason; unregistered, it is no longer asked.
func TestIdleAsksTheBusyProbes(t *testing.T) {
	c := useForTest(t, newControllable(testStart, 0))
	queued := 2
	unregisterQueue := RegisterBusyProbe("durable-run queue", func() (bool, string) {
		return queued > 0, "items queued"
	})
	unregisterQuiet := RegisterBusyProbe("quiet", func() (bool, string) { return false, "never" })
	defer unregisterQuiet()
	unregisterBare := RegisterBusyProbe("bare", func() (bool, string) { return true, "" })
	require.Equal(t, []string{"bare: busy", "durable-run queue: items queued"}, c.busy())

	unregisterBare()
	unregisterBare() // idempotent
	queued = 0
	require.Empty(t, c.busy())
	queued = 1
	unregisterQueue()
	require.Empty(t, c.busy())
}

func TestIdleNamesTrackedWork(t *testing.T) {
	c := useForTest(t, newControllable(testStart, 0))
	require.Empty(t, c.busy())

	first := Track("reconcile")
	second := Track("reconcile")
	poll := Track("capability poll")
	require.Equal(t, []string{"capability poll: 1 in flight", "reconcile: 2 in flight"}, c.busy())

	first()
	first() // done is idempotent
	poll()
	require.Equal(t, []string{"reconcile: 1 in flight"}, c.busy())
	second()
	require.Empty(t, c.busy())
}

// TestIdleWaitsForAFiredValueToBeReceived: a tick in the channel is work
// about to start; once received it is the receiver's to track.
func TestIdleWaitsForAFiredValueToBeReceived(t *testing.T) {
	c := newControllable(testStart, 0)
	ticker := c.NewTicker(time.Minute)
	defer ticker.Stop()
	require.Empty(t, c.busy(), "a ticker due later keeps nothing busy")

	_, err := c.Advance(time.Minute)
	require.NoError(t, err)
	busy := c.busy()
	require.Len(t, busy, 1)
	require.Contains(t, busy[0], "ticker of clock.TestIdleWaitsForAFiredValueToBeReceived: fired")
	require.Contains(t, busy[0], "not received")

	<-ticker.C()
	require.Empty(t, c.busy())
}

// TestIdleForgetsAnAbandonedValue: a value nobody takes for a second no
// longer counts, nor does one Stop drained.
func TestIdleForgetsAnAbandonedValue(t *testing.T) {
	c := newControllable(testStart, 0)
	abandoned := c.NewTimer(time.Minute).(*timer)
	stopped := c.NewTimer(time.Minute)
	_, err := c.Advance(time.Minute)
	require.NoError(t, err)
	require.Len(t, c.busy(), 2)

	stopped.Stop()
	c.mu.Lock()
	abandoned.firedAt = time.Now().Add(-abandonAfter)
	c.mu.Unlock()
	require.Empty(t, c.busy())
}

func TestIdleCountsARunningCallback(t *testing.T) {
	c := newControllable(testStart, 0)
	release := make(chan struct{})
	c.AfterFunc(time.Minute, func() { <-release })
	_, err := c.Advance(time.Minute)
	require.NoError(t, err)
	require.Equal(t, []string{"AfterFunc of clock.TestIdleCountsARunningCallback: 1 running"}, c.busy())
	close(release)
	require.Eventually(t, func() bool { return len(c.busy()) == 0 }, 5*time.Second, time.Millisecond)
}

// TestIdleNamesADueTimer: a timer whose deadline passed but which has not
// fired yet -- on a clock that follows the system time, the moment before its
// wake-up runs -- keeps the process busy.
func TestIdleNamesADueTimer(t *testing.T) {
	c := newControllable(testStart, 0)
	due := c.NewTimer(time.Minute).(*timer)
	c.mu.Lock()
	due.deadline = c.Now()
	c.mu.Unlock()
	require.Equal(t, []string{"timer of clock.TestIdleNamesADueTimer: due, not fired"}, c.busy())
	due.Stop()
	require.Empty(t, c.busy())
}

func TestFiredValuesAreForgottenOnceReceived(t *testing.T) {
	c := newControllable(testStart, 0)
	for i := 0; i < firedSweepAt+10; i++ {
		tm := c.NewTimer(0)
		<-tm.C()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	require.LessOrEqual(t, len(c.fired), firedSweepAt, "firing sweeps the values received meanwhile")
}

func TestCallerSiteNamesTheCreatorOutsideThePackage(t *testing.T) {
	c := useForTest(t, newControllable(testStart, 0))
	ticker := NewTicker(time.Minute) // through the package-level wrapper
	defer ticker.Stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	for tm := range c.armed {
		require.Equal(t, "clock.TestCallerSiteNamesTheCreatorOutsideThePackage", tm.site)
	}
	require.Len(t, c.armed, 1)
}
