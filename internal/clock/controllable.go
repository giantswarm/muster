package clock

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	k8sclock "k8s.io/utils/clock"
)

// controllable is the process clock the test harness controls: the system
// time, or a frozen start, plus an offset that only Advance grows. Its timers,
// tickers and AfterFuncs are woken by Advance when they become due, and on a
// clock that follows the system time also by the system time passing. It
// keeps what the idle verb needs: the armed timers, the fired values not yet
// received, the callbacks running and the tracked work.
type controllable struct {
	// frozen is set when the clock does not follow the system time: Now is
	// start plus the offset, and only Advance fires timers.
	frozen bool
	start  time.Time
	// offset is how far the clock has been advanced, in nanoseconds.
	offset atomic.Int64

	mu sync.Mutex
	// armed are the timers waiting for their deadline.
	armed map[*timer]struct{}
	// fired are the channel timers whose last value may still wait in the
	// channel (idle.go).
	fired map[*timer]struct{}
	// callbacks counts the AfterFunc callbacks running, by creation site.
	callbacks map[string]int
	// work counts the tracked work in flight, by kind (idle.go).
	work map[string]int

	// probesMu guards probes, apart from mu: a probe takes its owner's lock,
	// and its owner may hold that lock while it arms a timer.
	probesMu sync.Mutex
	// probes are the registered busy probes (idle.go).
	probes map[*busyProbe]struct{}
}

var _ Clock = (*controllable)(nil)

// newControllable returns a controllable clock at the system time, or frozen
// at start when start is set, advanced by offset from its first instant.
func newControllable(start time.Time, offset time.Duration) *controllable {
	c := &controllable{
		frozen:    !start.IsZero(),
		start:     start,
		armed:     make(map[*timer]struct{}),
		fired:     make(map[*timer]struct{}),
		callbacks: make(map[string]int),
		work:      make(map[string]int),
		probes:    make(map[*busyProbe]struct{}),
	}
	c.offset.Store(int64(offset))
	return c
}

// Now returns the start, or the system time, plus the offset.
func (c *controllable) Now() time.Time {
	if c.frozen {
		return c.start.Add(c.Offset())
	}
	return time.Now().Add(c.Offset())
}

// Offset returns how far the clock has been advanced.
func (c *controllable) Offset() time.Duration {
	return time.Duration(c.offset.Load())
}

// Since returns the time elapsed since t on this clock.
func (c *controllable) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

// After returns the channel of a timer that fires once d has passed.
func (c *controllable) After(d time.Duration) <-chan time.Time {
	return c.arm(&timer{ch: make(chan time.Time, 1)}, d).ch
}

// NewTimer returns a timer that sends the time on its channel once d has
// passed. Stop and Reset leave no stale value in the channel, as on a
// time.Timer since Go 1.23.
func (c *controllable) NewTimer(d time.Duration) Timer {
	return c.arm(&timer{ch: make(chan time.Time, 1)}, d)
}

// AfterFunc runs f in its own goroutine once d has passed. The timer's C is
// nil, as a time.AfterFunc timer's is.
func (c *controllable) AfterFunc(d time.Duration, f func()) Timer {
	return c.arm(&timer{f: f}, d)
}

// NewTicker returns a ticker whose first tick is due d from now and each
// following one d after the last; a clock advanced by many intervals yields
// one tick, not one per interval skipped. It panics on a non-positive d.
func (c *controllable) NewTicker(d time.Duration) k8sclock.Ticker {
	if d <= 0 {
		panic("clock: non-positive interval for NewTicker")
	}
	return ticker{c.arm(&timer{ch: make(chan time.Time, 1), period: d}, d)}
}

// Tick returns the channel of a ticker that is never stopped; nil for a
// non-positive d, as time.Tick does.
func (c *controllable) Tick(d time.Duration) <-chan time.Time {
	if d <= 0 {
		return nil
	}
	return c.NewTicker(d).C()
}

// Sleep blocks until d has passed on this clock: on a frozen clock, until it
// is advanced past it.
func (c *controllable) Sleep(d time.Duration) {
	if d <= 0 {
		return
	}
	<-c.After(d)
}

// Advance moves the clock forward by d and returns the total offset. Every
// timer, ticker and AfterFunc that has become due fires, in deadline order,
// before Advance returns. A negative d is refused: the clock only moves
// forward.
func (c *controllable) Advance(d time.Duration) (time.Duration, error) {
	if d < 0 {
		return c.Offset(), fmt.Errorf("clock: cannot move backwards by %s", -d)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	total := time.Duration(c.offset.Add(int64(d)))
	now := c.Now()
	var due []*timer
	for t := range c.armed {
		if wait := t.deadline.Sub(now); wait > 0 {
			// Nearer on the system time by d.
			c.wakeLocked(t, wait)
			continue
		}
		due = append(due, t)
	}
	slices.SortFunc(due, func(a, b *timer) int { return a.deadline.Compare(b.deadline) })
	for _, t := range due {
		c.fireLocked(t, now)
	}
	return total, nil
}

// arm records where t was created and puts its deadline d from now.
func (c *controllable) arm(t *timer, d time.Duration) *timer {
	t.c = c
	t.site = callerSite()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armLocked(t, d)
	return t
}

// armLocked puts t's deadline d from now; a deadline already reached fires
// at once.
func (c *controllable) armLocked(t *timer, d time.Duration) {
	now := c.Now()
	t.deadline = now.Add(d)
	c.armed[t] = struct{}{}
	if d <= 0 {
		c.fireLocked(t, now)
		return
	}
	c.wakeLocked(t, d)
}

// wakeLocked has the system time wake t after wait, replacing the wake-up it
// had; a frozen clock has none, only Advance fires its timers.
func (c *controllable) wakeLocked(t *timer, wait time.Duration) {
	c.unwakeLocked(t)
	if c.frozen {
		return
	}
	gen := t.gen
	t.system = time.AfterFunc(wait, func() { c.systemWake(t, gen) })
}

// unwakeLocked cancels t's wake-up on the system time; one already on its way
// finds its generation outdated and does nothing.
func (c *controllable) unwakeLocked(t *timer) {
	if t.system != nil {
		t.system.Stop()
		t.system = nil
	}
	t.gen++
}

// systemWake fires t when the system time has brought its deadline.
func (c *controllable) systemWake(t *timer, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, armed := c.armed[t]; !armed || t.gen != gen {
		return
	}
	now := c.Now()
	if wait := t.deadline.Sub(now); wait > 0 {
		c.wakeLocked(t, wait)
		return
	}
	c.fireLocked(t, now)
}

// fireLocked delivers t at now: a ticker is re-armed one interval on, a
// timer disarmed; an AfterFunc's callback starts, a channel timer's value is
// sent unless the previous one still waits in the channel.
func (c *controllable) fireLocked(t *timer, now time.Time) {
	if t.period > 0 {
		t.deadline = now.Add(t.period)
		c.wakeLocked(t, t.period)
	} else {
		delete(c.armed, t)
		c.unwakeLocked(t)
	}
	if t.f != nil {
		c.callbacks[t.site]++
		go c.runCallback(t)
		return
	}
	select {
	case t.ch <- now:
		c.noteFiredLocked(t)
	default:
	}
}

// runCallback runs an AfterFunc's callback, counted as running until it
// returns.
func (c *controllable) runCallback(t *timer) {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.callbacks[t.site]--; c.callbacks[t.site] <= 0 {
			delete(c.callbacks, t.site)
		}
	}()
	t.f()
}

// stopLocked disarms t and drains a value still waiting in its channel. It
// reports whether that stopped the timer: it was armed, or had fired a value
// nobody received, which as on a time.Timer since Go 1.23 never arrives.
func (c *controllable) stopLocked(t *timer) bool {
	_, active := c.armed[t]
	delete(c.armed, t)
	c.unwakeLocked(t)
	if t.ch != nil {
		select {
		case <-t.ch:
			active = true
		default:
		}
		delete(c.fired, t)
	}
	return active
}

// timer is a timer, ticker or AfterFunc of a controllable clock.
type timer struct {
	c *controllable
	// ch receives the values of a timer or ticker; nil for an AfterFunc.
	ch chan time.Time
	// f is an AfterFunc's callback.
	f func()
	// period is a ticker's interval; zero for a timer.
	period time.Duration
	// site names the function that created the timer, for the idle verb.
	site string

	// Guarded by c.mu.
	deadline time.Time
	// firedAt is the system time the value waiting in ch was sent at.
	firedAt time.Time
	// system wakes the timer on the system time; nil on a frozen clock.
	system *time.Timer
	// gen outdates a system wake-up that Stop, Reset or Advance replaced.
	gen uint64
}

// C returns the channel the timer's value is sent on; nil for an AfterFunc.
func (t *timer) C() <-chan time.Time {
	return t.ch
}

// Stop prevents the timer from firing. It returns true if the call stopped
// it, false if it had already fired and been received, or been stopped.
func (t *timer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	return t.c.stopLocked(t)
}

// Reset stops the timer and arms it to fire d from now. It returns whether
// the timer had been active.
func (t *timer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	active := t.c.stopLocked(t)
	t.c.armLocked(t, d)
	return active
}

// kind names the timer in the idle verb's answer.
func (t *timer) kind() string {
	switch {
	case t.f != nil:
		return "AfterFunc"
	case t.period > 0:
		return "ticker"
	default:
		return "timer"
	}
}

// ticker is a timer with a period, under the Ticker interface.
type ticker struct{ t *timer }

// C returns the channel the ticks are delivered on.
func (k ticker) C() <-chan time.Time {
	return k.t.ch
}

// Stop turns off the ticker and drains a tick nobody received.
func (k ticker) Stop() {
	k.t.Stop()
}
