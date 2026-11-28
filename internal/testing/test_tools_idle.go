package testing

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/clock"
)

const (
	// defaultWaitIdleTimeout is how long test_wait_idle waits when the step
	// names no timeout.
	defaultWaitIdleTimeout = 30 * time.Second
	// idleConfirmInterval is how far apart the two idle answers
	// test_wait_idle needs are: work handed from one goroutine to another
	// between two tracked stretches -- a value received from a channel, an
	// event on its way to the reconciler's queue -- is busy again by then.
	idleConfirmInterval = 50 * time.Millisecond
)

// handleWaitIdle waits until the instance's muster serve is idle: no
// reconcile queued or running, no poll or tick being handled, no timer or
// ticker on its clock due and not yet received (the idle verb of the clock
// control socket, see internal/clock). It answers {idle: true, waited} once
// two answers idleConfirmInterval apart say idle, and fails at the timeout
// naming what was busy last. A scenario waits for it before asserting that
// nothing more happens: exactly one run, no second call.
//
// Args:
//   - timeout: Optional. How long to wait (a Go duration, default 30s).
func (h *TestToolsHandler) handleWaitIdle(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	timeout := defaultWaitIdleTimeout
	if raw, ok := args["timeout"]; ok {
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("timeout must be a duration string (e.g. '30s'), got %v", raw)
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return nil, fmt.Errorf("invalid timeout: %w", err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("timeout must be positive, got %s", d)
		}
		timeout = d
	}
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	views := replicaViews(h.currentInstance)
	sockets := make(map[string]string, len(views))
	for i, name := range replicaNames(views) {
		if views[i].ClockSocketPath == "" {
			return nil, fmt.Errorf("%s of instance %s has no clock control socket", name, h.currentInstance.ID)
		}
		sockets[name] = views[i].ClockSocketPath
	}
	waited, err := waitIdle(ctx, sockets, timeout, idleConfirmInterval)
	if err != nil {
		return nil, err
	}
	if h.debug {
		h.logger.Debug("💤 muster serve idle after %s\n", waited)
	}
	return map[string]interface{}{
		"idle":   true,
		"waited": waited.String(),
	}, nil
}

// waitIdle polls the idle verb on every replica's socket (by replica name)
// every interval until two polls in a row find every replica idle, and
// returns how long that took. It fails at the timeout, or when ctx ends,
// naming what the last busy answer named.
func waitIdle(ctx context.Context, sockets map[string]string, timeout, interval time.Duration) (time.Duration, error) {
	start := time.Now()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	poll := time.NewTicker(interval)
	defer poll.Stop()

	idleInARow := 0
	var lastBusy []string
	for {
		busy, err := replicasBusy(sockets)
		if err != nil {
			return 0, err
		}
		if len(busy) == 0 {
			if idleInARow++; idleInARow == 2 {
				return time.Since(start).Round(time.Millisecond), nil
			}
		} else {
			idleInARow = 0
			lastBusy = busy
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("stopped waiting for muster serve to be idle after %s (busy: %s): %w", time.Since(start).Round(time.Millisecond), describeBusy(lastBusy), ctx.Err())
		case <-deadline.C:
			return 0, fmt.Errorf("muster serve not idle after %s, busy: %s", timeout, describeBusy(lastBusy))
		case <-poll.C:
		}
	}
}

// replicasBusy asks every replica's idle verb and returns what is busy; a
// single replica's answer as it is, several prefixed with the replica.
func replicasBusy(sockets map[string]string) ([]string, error) {
	names := make([]string, 0, len(sockets))
	for name := range sockets {
		names = append(names, name)
	}
	sort.Strings(names)
	var busy []string
	for _, name := range names {
		answer, err := clock.RemoteIdle(sockets[name])
		if err != nil {
			return nil, fmt.Errorf("muster serve (%s) answers no idle verb on its clock control socket (a release that ignores %s cannot be waited on): %w", name, clock.EnvControlSocket, err)
		}
		for _, b := range answer {
			if len(sockets) > 1 {
				b = name + ": " + b
			}
			busy = append(busy, b)
		}
	}
	return busy, nil
}

// describeBusy joins the idle verb's busy answer for an error.
func describeBusy(busy []string) string {
	if len(busy) == 0 {
		return "nothing named (idle only once in a row)"
	}
	return strings.Join(busy, "; ")
}
