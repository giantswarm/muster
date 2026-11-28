package clock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	k8sclock "k8s.io/utils/clock"
)

// testStart is the frozen start of the tests' clocks.
var testStart = time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)

// useForTest makes c the process clock for the rest of the test. The process
// clock is process-wide, so tests that swap it run sequentially.
func useForTest(t *testing.T, c *controllable) *controllable {
	t.Helper()
	prev := process()
	current.Store(&processClock{Clock: c, controlled: c})
	t.Cleanup(func() { current.Store(prev) })
	return c
}

// useSystemTimeForTest makes the process clock the production one for the
// rest of the test.
func useSystemTimeForTest(t *testing.T) {
	t.Helper()
	prev := process()
	current.Store(newProcessClock(config{}))
	t.Cleanup(func() { current.Store(prev) })
}

// received reports whether ch holds a value, taking it.
func received(ch <-chan time.Time) (time.Time, bool) {
	select {
	case v := <-ch:
		return v, true
	default:
		return time.Time{}, false
	}
}

func TestProductionProcessClockIsTheSystemTimeAndCannotMove(t *testing.T) {
	useSystemTimeForTest(t)
	_, isReal := Process().(k8sclock.RealClock)
	require.True(t, isReal, "production runs on k8s.io/utils/clock.RealClock")
	require.WithinDuration(t, time.Now(), Now(), 50*time.Millisecond)
	require.Zero(t, Offset())

	_, err := Advance(time.Minute)
	require.ErrorIs(t, err, errNotControllable)
	require.Zero(t, Offset())

	ticker := NewTicker(time.Hour)
	ticker.Stop()
	require.Panics(t, func() { NewTicker(0) })
}

func TestNowFollowsTheSystemTimePlusTheOffset(t *testing.T) {
	useForTest(t, newControllable(time.Time{}, 0))
	before := time.Now()
	require.WithinDuration(t, before, Now(), 50*time.Millisecond)
	require.Zero(t, Offset())

	total, err := Advance(31 * time.Minute)
	require.NoError(t, err)
	require.Equal(t, 31*time.Minute, total)
	require.Equal(t, 31*time.Minute, Offset())
	require.WithinDuration(t, time.Now().Add(31*time.Minute), Now(), 50*time.Millisecond)

	// Since and Until measure on the advanced clock.
	require.InDelta(t, (31 * time.Minute).Seconds(), Since(before).Seconds(), 1)
	require.InDelta(t, (-31 * time.Minute).Seconds(), Until(before).Seconds(), 1)

	// The offset accumulates.
	total, err = Advance(time.Minute)
	require.NoError(t, err)
	require.Equal(t, 32*time.Minute, total)
}

func TestAdvanceRefusesToMoveBackwards(t *testing.T) {
	useForTest(t, newControllable(testStart, 0))
	_, err := Advance(-time.Second)
	require.ErrorContains(t, err, "cannot move backwards")
	require.Zero(t, Offset())
	require.Equal(t, testStart, Now())
}

func TestNewTickerRefusesANonPositiveInterval(t *testing.T) {
	useForTest(t, newControllable(testStart, 0))
	require.Panics(t, func() { NewTicker(0) })
}

// TestTickerFiresWhenTheClockIsAdvancedPastItsNextTick: a ticker due in an
// hour fires when the clock moves past that hour, once, and its following
// tick is an hour after the advance. On the frozen clock the tick is in the
// channel when Advance returns.
func TestTickerFiresWhenTheClockIsAdvancedPastItsNextTick(t *testing.T) {
	useForTest(t, newControllable(testStart, 0))
	ticker := NewTicker(time.Hour)
	defer ticker.Stop()

	_, ok := received(ticker.C)
	require.False(t, ok, "a ticker due in an hour must not tick before the clock moved")

	_, err := Advance(3 * time.Hour)
	require.NoError(t, err)
	tick, ok := received(ticker.C)
	require.True(t, ok, "the ticker did not fire after the clock passed its next tick")
	require.Equal(t, testStart.Add(3*time.Hour), tick)

	// Three hours skipped yield one tick, not three; the next is an hour out.
	_, ok = received(ticker.C)
	require.False(t, ok, "skipped intervals must not be delivered as extra ticks")
	_, err = Advance(30 * time.Minute)
	require.NoError(t, err)
	_, ok = received(ticker.C)
	require.False(t, ok, "half an interval after the last tick nothing is due")
	_, err = Advance(30 * time.Minute)
	require.NoError(t, err)
	tick, ok = received(ticker.C)
	require.True(t, ok, "the ticker did not fire after a full interval on the clock")
	require.Equal(t, testStart.Add(4*time.Hour), tick)
}

// TestTickerFiresOnTheSystemTime: on a clock that follows the system time,
// without an advance the ticker is a time.Ticker.
func TestTickerFiresOnTheSystemTime(t *testing.T) {
	useForTest(t, newControllable(time.Time{}, 0))
	ticker := NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for i := 0; i < 3; i++ {
		select {
		case <-ticker.C:
		case <-time.After(5 * time.Second):
			t.Fatalf("tick %d did not arrive on the system time", i+1)
		}
	}
}

func TestStoppedTickerIsForgotten(t *testing.T) {
	c := useForTest(t, newControllable(testStart, 0))
	ticker := NewTicker(time.Hour)
	ticker.Stop()
	ticker.Stop() // idempotent
	c.mu.Lock()
	require.Empty(t, c.armed)
	c.mu.Unlock()
	_, err := Advance(2 * time.Hour)
	require.NoError(t, err)
	_, ok := received(ticker.C)
	require.False(t, ok, "a stopped ticker must not tick")
}
