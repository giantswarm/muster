package clock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/util/workqueue"
)

// TestClockPlugsIntoAWorkQueue: a client-go delaying queue built on the
// controllable clock hands out an item added with a delay only once the
// clock has been advanced past it -- the requeue a controller-runtime
// RequeueAfter schedules.
func TestClockPlugsIntoAWorkQueue(t *testing.T) {
	c := newControllable(testStart, 0)
	q := workqueue.NewTypedDelayingQueueWithConfig(workqueue.TypedDelayingQueueConfig[string]{Clock: c})
	defer q.ShutDown()

	q.AddAfter("run-1", 10*time.Minute)
	got := make(chan string, 1)
	go func() {
		item, shutdown := q.Get()
		if !shutdown {
			q.Done(item)
			got <- item
		}
	}()
	// The queue's waiting loop arms its timer asynchronously; advance once it
	// has, so the item becomes ready.
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for tm := range c.armed {
			if tm.period == 0 {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond)
	require.Zero(t, q.Len(), "nothing is ready before the clock moved")
	_, err := c.Advance(10 * time.Minute)
	require.NoError(t, err)
	select {
	case item := <-got:
		require.Equal(t, "run-1", item)
	case <-time.After(5 * time.Second):
		t.Fatal("the delayed item did not become ready when the clock passed its delay")
	}
}

func TestFrozenClockStandsStillBetweenAdvances(t *testing.T) {
	c := newControllable(testStart, 90*time.Second)
	require.Equal(t, testStart.Add(90*time.Second), c.Now())
	require.Equal(t, c.Now(), c.Now(), "a frozen clock does not follow the system time")
	require.Equal(t, 90*time.Second, c.Since(testStart))

	total, err := c.Advance(time.Minute)
	require.NoError(t, err)
	require.Equal(t, 150*time.Second, total)
	require.Equal(t, testStart.Add(150*time.Second), c.Now())
}

func TestTimerFiresOnlyWhenAdvancedPastItsDeadline(t *testing.T) {
	c := newControllable(testStart, 0)
	timer := c.NewTimer(10 * time.Second)
	_, err := c.Advance(9 * time.Second)
	require.NoError(t, err)
	_, ok := received(timer.C())
	require.False(t, ok)

	_, err = c.Advance(time.Second)
	require.NoError(t, err)
	v, ok := received(timer.C())
	require.True(t, ok)
	require.Equal(t, testStart.Add(10*time.Second), v)

	_, err = c.Advance(time.Hour)
	require.NoError(t, err)
	_, ok = received(timer.C())
	require.False(t, ok, "a timer fires once")
	require.False(t, timer.Stop(), "a timer fired and received is not stopped")
}

func TestAfterAndZeroDurationTimers(t *testing.T) {
	c := newControllable(testStart, 0)
	_, ok := received(c.NewTimer(0).C())
	require.True(t, ok, "a timer due now fires at once")

	after := c.After(time.Minute)
	_, err := c.Advance(time.Minute)
	require.NoError(t, err)
	_, ok = received(after)
	require.True(t, ok)
}

// TestStopAndResetLeaveNoStaleValue: as on a time.Timer since Go 1.23, a
// value fired but not received is drained by Stop and Reset, which then
// report the timer as stopped.
func TestStopAndResetLeaveNoStaleValue(t *testing.T) {
	c := newControllable(testStart, 0)

	armed := c.NewTimer(time.Minute)
	require.True(t, armed.Stop())
	require.False(t, armed.Stop())
	_, err := c.Advance(time.Hour)
	require.NoError(t, err)
	_, ok := received(armed.C())
	require.False(t, ok, "a stopped timer does not fire")

	unreceived := c.NewTimer(time.Minute)
	_, err = c.Advance(time.Minute)
	require.NoError(t, err)
	require.True(t, unreceived.Stop(), "stopping a fired, unreceived timer stops it")
	_, ok = received(unreceived.C())
	require.False(t, ok, "Stop drains the value nobody received")

	reset := c.NewTimer(time.Minute)
	_, err = c.Advance(time.Minute)
	require.NoError(t, err)
	require.True(t, reset.Reset(time.Hour))
	_, ok = received(reset.C())
	require.False(t, ok, "Reset drains the value nobody received")
	_, err = c.Advance(59 * time.Minute)
	require.NoError(t, err)
	_, ok = received(reset.C())
	require.False(t, ok)
	_, err = c.Advance(time.Minute)
	require.NoError(t, err)
	v, ok := received(reset.C())
	require.True(t, ok)
	require.Equal(t, testStart.Add(2*time.Hour+2*time.Minute), v)
	require.False(t, reset.Reset(time.Minute), "a timer fired and received was not active")
}

func TestAfterFuncRunsWhenAdvancedAndNotWhenStopped(t *testing.T) {
	c := newControllable(testStart, 0)
	ran := make(chan struct{})
	timer := c.AfterFunc(time.Minute, func() { close(ran) })
	require.Nil(t, timer.C(), "an AfterFunc timer has no channel")
	_, err := c.Advance(time.Minute)
	require.NoError(t, err)
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the callback did not run when the clock passed its deadline")
	}

	stopped := c.AfterFunc(time.Minute, func() { t.Error("a stopped AfterFunc must not run") })
	require.True(t, stopped.Stop())
	_, err = c.Advance(time.Hour)
	require.NoError(t, err)
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Empty(t, c.armed)
	require.Empty(t, c.callbacks, "the stopped callback was never started")
}

func TestTickAndSleep(t *testing.T) {
	c := newControllable(testStart, 0)
	require.Nil(t, c.Tick(0))
	tick := c.Tick(time.Minute)
	_, err := c.Advance(time.Minute)
	require.NoError(t, err)
	_, ok := received(tick)
	require.True(t, ok)

	c.Sleep(0)
	woke := make(chan struct{})
	go func() {
		c.Sleep(time.Hour)
		close(woke)
	}()
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.armed) == 2 // the Tick's ticker and the sleeper's timer
	}, 5*time.Second, time.Millisecond)
	_, err = c.Advance(time.Hour)
	require.NoError(t, err)
	select {
	case <-woke:
	case <-time.After(5 * time.Second):
		t.Fatal("Sleep did not return when the clock passed its duration")
	}
}

// TestTimersFireOnTheSystemTime: a clock that follows the system time fires
// its timers when the system time brings them, and when an advance does.
func TestTimersFireOnTheSystemTime(t *testing.T) {
	c := newControllable(time.Time{}, 0)
	select {
	case <-c.NewTimer(10 * time.Millisecond).C():
	case <-time.After(5 * time.Second):
		t.Fatal("the timer did not fire on the system time")
	}
	ran := make(chan struct{})
	c.AfterFunc(10*time.Millisecond, func() { close(ran) })
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the callback did not run on the system time")
	}

	// An advance to just short of an hour leaves the rest to the system time.
	nearly := c.NewTimer(time.Hour)
	_, err := c.Advance(time.Hour - 10*time.Millisecond)
	require.NoError(t, err)
	select {
	case <-nearly.C():
	case <-time.After(5 * time.Second):
		t.Fatal("the timer an advance brought near did not fire on the system time")
	}

	whole := c.NewTimer(time.Hour)
	_, err = c.Advance(time.Hour)
	require.NoError(t, err)
	_, ok := received(whole.C())
	require.True(t, ok, "an advance past the deadline fires the timer before it returns")
}

// TestOutdatedSystemWakeIsIgnored: a system wake-up that Stop or Reset
// replaced does nothing when it arrives.
func TestOutdatedSystemWakeIsIgnored(t *testing.T) {
	c := newControllable(time.Time{}, 0)
	replaced := c.NewTimer(time.Hour).(*timer)
	c.mu.Lock()
	gen := replaced.gen
	c.mu.Unlock()
	replaced.Reset(time.Hour)
	_, err := c.Advance(time.Hour)
	require.NoError(t, err)
	_, ok := received(replaced.C())
	require.True(t, ok)

	c.systemWake(replaced, gen)
	_, ok = received(replaced.C())
	require.False(t, ok, "the outdated wake-up must not fire the timer again")

	early := c.NewTimer(time.Hour).(*timer)
	c.mu.Lock()
	gen = early.gen
	c.mu.Unlock()
	c.systemWake(early, gen)
	_, ok = received(early.C())
	require.False(t, ok, "a wake-up before the deadline re-arms instead of firing")
	require.True(t, early.Stop())
}
