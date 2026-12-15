package clock

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	k8sclock "k8s.io/utils/clock"
)

// Clock is the clock muster's controllers take in their constructors:
// k8s.io/utils/clock's WithTickerAndDelayedExecution, so it is also the Clock
// of a client-go work queue. Production passes Process().
type Clock = k8sclock.WithTickerAndDelayedExecution

// Timer is a timer of a Clock, from NewTimer or AfterFunc.
type Timer = k8sclock.Timer

// errNotControllable refuses to move a process clock that is the system time.
var errNotControllable = errors.New("clock: the process clock is the system time (" + EnvControlSocket + " is unset) and cannot be advanced")

// processClock is the process's clock and, when the harness controls it, the
// controllable clock behind it; nil in production.
type processClock struct {
	Clock
	controlled *controllable
}

var (
	current  atomic.Pointer[processClock]
	initOnce sync.Once
)

// process returns the process clock, choosing it from the environment on
// first use: the harness sets the variables before it starts the process.
func process() *processClock {
	if p := current.Load(); p != nil {
		return p
	}
	initOnce.Do(func() {
		// An invalid start or offset leaves the clock controllable but
		// unshifted; StartControl reports the error, and muster serve exits.
		cfg, _ := configFromEnv()
		current.CompareAndSwap(nil, newProcessClock(cfg))
	})
	return current.Load()
}

// newProcessClock returns the system time, or the controllable clock cfg
// asks for when it names a control socket.
func newProcessClock(cfg config) *processClock {
	if cfg.socket == "" {
		return &processClock{Clock: k8sclock.RealClock{}}
	}
	c := newControllable(cfg.start, cfg.offset)
	return &processClock{Clock: c, controlled: c}
}

// Process returns the process clock: the system time in production, the
// controllable clock when the test harness selected one.
func Process() Clock {
	return process().Clock
}

// Now returns the current time on the process clock.
func Now() time.Time {
	return process().Now()
}

// Controlled reports whether the test harness controls the process clock:
// false in production, where it is the system time.
func Controlled() bool {
	return process().controlled != nil
}

// Offset returns how far the process clock has been advanced past the time it
// started from; always zero in production.
func Offset() time.Duration {
	if c := process().controlled; c != nil {
		return c.Offset()
	}
	return 0
}

// Since returns the time elapsed since t on the process clock.
func Since(t time.Time) time.Duration {
	return process().Since(t)
}

// Until returns the duration until t on the process clock.
func Until(t time.Time) time.Duration {
	return t.Sub(Now())
}

// Advance moves the process clock forward by d and returns its total offset.
// Each due timer, ticker and AfterFunc fires once at the landing instant. A
// negative d is refused: the clock only moves forward. So is any d in
// production, where the process clock is the system time.
func Advance(d time.Duration) (time.Duration, error) {
	c := process().controlled
	if c == nil {
		return 0, errNotControllable
	}
	return c.Advance(d)
}

// Ticker delivers ticks at intervals on the process clock, like time.Ticker,
// and also when the clock is advanced past its next tick. A receiver that has
// not taken the previous tick is not sent a second one. It is the process
// clock's NewTicker with a channel field, for the callers that predate Clock.
type Ticker struct {
	// C is the channel on which the ticks are delivered.
	C <-chan time.Time

	t k8sclock.Ticker
}

// NewTicker returns a Ticker on the process clock whose first tick is due d
// from now. It panics on a non-positive d, as time.NewTicker does.
func NewTicker(d time.Duration) *Ticker {
	t := Process().NewTicker(d)
	return &Ticker{C: t.C(), t: t}
}

// Stop turns off the ticker. No more ticks are sent; C is not closed.
func (t *Ticker) Stop() {
	t.t.Stop()
}
