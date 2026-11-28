package clock

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// abandonAfter is how long, on the system time, a fired value may wait in its
// channel before it no longer counts as work about to start. A receiver takes
// a value within microseconds; one still there after a second belongs to a
// select that returned on another branch without stopping its timer -- as
// client-go's delaying queue leaves its next-ready timer when a heartbeat
// drained the queue first -- and would otherwise keep the process busy until
// that timer is reused.
const abandonAfter = time.Second

// firedSweepAt bounds the fired set between idle checks: past it, firing
// another value first forgets the values received or abandoned meanwhile.
const firedSweepAt = 256

// noop is the done of Track on a clock nobody controls.
func noop() {}

// Track marks one piece of work of the given kind -- a reconcile, a poll, a
// tick's handling -- as in flight until done is called, and the idle verb
// answers busy meanwhile. Call Track before handing the work to another
// goroutine and done when it has finished, so no gap opens between a timer's
// value being received and its work being tracked. done may be called more
// than once. In production, where nothing serves the idle verb, Track costs
// an atomic load and a compare and returns a no-op.
func Track(kind string) (done func()) {
	c := process().controlled
	if c == nil {
		return noop
	}
	return c.track(kind)
}

// track counts one piece of work of kind until the returned done.
func (c *controllable) track(kind string) func() {
	c.mu.Lock()
	c.work[kind]++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.work[kind]--; c.work[kind] <= 0 {
				delete(c.work, kind)
			}
		})
	}
}

// busyProbe is one registered probe.
type busyProbe struct {
	name  string
	probe func() (busy bool, why string)
}

// RegisterBusyProbe adds a probe the idle verb consults: while it answers
// busy, so is the process, named "<name>: <why>". It reports what Track
// cannot see because no code runs for it -- a work queue's items queued but
// not yet handed to a worker (queue.Len() > 0). The probe runs on the idle
// verb's goroutine and may take its owner's locks; it must not block for
// long. unregister removes it and may be called more than once. In
// production the probe is never called, and registering costs an atomic load
// and a compare.
func RegisterBusyProbe(name string, probe func() (busy bool, why string)) (unregister func()) {
	c := process().controlled
	if c == nil {
		return noop
	}
	return c.registerBusyProbe(name, probe)
}

func (c *controllable) registerBusyProbe(name string, probe func() (bool, string)) func() {
	p := &busyProbe{name: name, probe: probe}
	c.probesMu.Lock()
	c.probes[p] = struct{}{}
	c.probesMu.Unlock()
	return func() {
		c.probesMu.Lock()
		defer c.probesMu.Unlock()
		delete(c.probes, p)
	}
}

// probesBusy asks every registered probe, holding none of the clock's locks.
func (c *controllable) probesBusy() []string {
	c.probesMu.Lock()
	probes := make([]*busyProbe, 0, len(c.probes))
	for p := range c.probes {
		probes = append(probes, p)
	}
	c.probesMu.Unlock()
	var busy []string
	for _, p := range probes {
		if isBusy, why := p.probe(); isBusy {
			if why == "" {
				why = "busy"
			}
			busy = append(busy, p.name+": "+why)
		}
	}
	return busy
}

// busy reports what keeps the process from being idle, one sorted line each;
// none when it is idle: no busy probe answering busy, no tracked work in
// flight, no AfterFunc callback running, no timer due and not yet fired, no
// fired value still waiting in its channel. On a clock that follows the
// system time the answer is a snapshot: a timer may fall due a moment later.
func (c *controllable) busy() []string {
	busy := c.probesBusy()
	c.mu.Lock()
	defer c.mu.Unlock()
	for kind, n := range c.work {
		busy = append(busy, fmt.Sprintf("%s: %d in flight", kind, n))
	}
	for site, n := range c.callbacks {
		busy = append(busy, fmt.Sprintf("AfterFunc of %s: %d running", site, n))
	}
	now := c.Now()
	for t := range c.armed {
		if !now.Before(t.deadline) {
			busy = append(busy, fmt.Sprintf("%s of %s: due, not fired", t.kind(), t.site))
		}
	}
	c.sweepFiredLocked()
	for t := range c.fired {
		busy = append(busy, fmt.Sprintf("%s of %s: fired %s ago, not received", t.kind(), t.site, time.Since(t.firedAt).Round(time.Millisecond)))
	}
	slices.Sort(busy)
	return busy
}

// noteFiredLocked records that t's value now waits in its channel.
func (c *controllable) noteFiredLocked(t *timer) {
	t.firedAt = time.Now()
	c.fired[t] = struct{}{}
	if len(c.fired) > firedSweepAt {
		c.sweepFiredLocked()
	}
}

// sweepFiredLocked forgets the fired values that were received or abandoned.
func (c *controllable) sweepFiredLocked() {
	for t := range c.fired {
		if len(t.ch) == 0 || time.Since(t.firedAt) >= abandonAfter {
			delete(c.fired, t)
		}
	}
}

// packageDir is this package's directory as the runtime reports file names.
var packageDir = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Dir(file)
}()

// callerSite names the function outside this package that created a timer,
// e.g. "aggregator.(*AggregatorServer).runCapabilityPoller": the idle verb's
// answer says which timer keeps the process busy. Only the controllable clock
// pays for it.
func callerSite() string {
	var pcs [16]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		inPackage := filepath.Dir(frame.File) == packageDir && !strings.HasSuffix(frame.File, "_test.go")
		if !inPackage {
			return frame.Function[strings.LastIndex(frame.Function, "/")+1:]
		}
		if !more {
			return "unknown"
		}
	}
}
