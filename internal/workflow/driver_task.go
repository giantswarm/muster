package workflow

import (
	"context"
	"sync"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// The run of a task-augmented call (MCP tasks) goes on without its caller,
// who follows it by the run's ID.

// awaitPoll is how often an awaited run is read again, for the end of a run
// another replica drives; an end on this replica is told at once.
const awaitPoll = time.Second

// startDetached creates a run as start does and drives it in the
// background, as the caller of ctx, without them: the run of a
// task-augmented call. The returned run is a copy taken before it started.
func (d *driver) startDetached(ctx context.Context, workflow *api.Workflow, args map[string]interface{}) (*runstore.Run, runEnd) {
	run, st, recorded, end := d.create(ctx, workflow, args)
	if st == nil {
		return run, end
	}
	started := run.Clone()
	d.resumes.Add(1)
	done := clock.Track("workflow-run")
	go func() {
		defer func() {
			d.resumes.Done()
			done()
		}()
		d.execute(context.WithoutCancel(ctx), run, workflow, st, recorded, false)
	}()
	return started, runEnd{}
}

// await returns a run the caller of ctx sees once it ended.
func (d *driver) await(ctx context.Context, id string) (*api.WorkflowRun, error) {
	ticker := d.cfg.clock.NewTicker(awaitPoll)
	defer ticker.Stop()
	for {
		ended := d.ends.wait()
		run, err := d.visibleRun(ctx, id)
		if err != nil {
			return nil, err
		}
		if run.Status.Ended() {
			return d.get(ctx, &api.GetWorkflowRunRequest{RunID: id})
		}
		select {
		case <-ended:
		case <-ticker.C():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// endSignal tells every waiter at once that something ended.
type endSignal struct {
	mu sync.Mutex
	ch chan struct{}
}

// wait returns a channel closed at the next broadcast.
func (e *endSignal) wait() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ch == nil {
		e.ch = make(chan struct{})
	}
	return e.ch
}

// broadcast closes the channel of every waiter.
func (e *endSignal) broadcast() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ch != nil {
		close(e.ch)
		e.ch = nil
	}
}
