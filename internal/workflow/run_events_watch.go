package workflow

import (
	"context"
	"slices"
	"sync"

	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// runEventHub wakes the streams of core_workflow_run on this replica when a
// run here appends an event (runstore.Observed), so they poll at once
// instead of at their interval.
type runEventHub struct {
	mu       sync.Mutex
	watchers map[*runEventWatcher]struct{}
}

// runEventWatcher is one stream's wake-up, for the events of one workflow
// or, without one, of every workflow.
type runEventWatcher struct {
	ctx      context.Context
	workflow string
	wake     chan struct{}
}

func newRunEventHub() *runEventHub {
	return &runEventHub{watchers: map[*runEventWatcher]struct{}{}}
}

// watch returns a channel that receives whenever a run of workflow (every
// workflow when empty) appended events, until ctx ends. Wakes coalesce: a
// receiver that polls after a wake finds every event that caused it.
func (h *runEventHub) watch(ctx context.Context, workflow string) <-chan struct{} {
	w := &runEventWatcher{ctx: ctx, workflow: workflow, wake: make(chan struct{}, 1)}
	h.mu.Lock()
	h.watchers[w] = struct{}{}
	h.mu.Unlock()
	context.AfterFunc(ctx, func() {
		h.mu.Lock()
		delete(h.watchers, w)
		h.mu.Unlock()
	})
	return w.wake
}

// notify wakes the watchers of the workflows events belong to.
func (h *runEventHub) notify(events []runstore.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for w := range h.watchers {
		if w.ctx.Err() != nil {
			// Its stream ended; AfterFunc may not have run yet.
			delete(h.watchers, w)
			continue
		}
		if w.workflow != "" && !slices.ContainsFunc(events, func(e runstore.Event) bool { return e.Workflow == w.workflow }) {
			continue
		}
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

// watching is how many streams watch, for tests.
func (h *runEventHub) watching() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.watchers)
}
