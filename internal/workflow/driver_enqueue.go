package workflow

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// enqueueRequest describes a run to create as queued; a worker claims it.
type enqueueRequest struct {
	Workflow *api.Workflow
	Input    map[string]interface{}
	Subject  string
	ParentID string
	Starter  runstore.Starter
	// Namespace is the run's namespace; muster's when empty.
	Namespace string
	// ID names the run; a new UUID when empty. A run of this ID that
	// exists already is returned as it is: a parent that starts its child
	// again after a crash finds the child it started.
	ID string
	// Depth is how deep the run is in a chain of child runs.
	Depth int
	// DryRun makes the run dry: its parent is.
	DryRun bool
}

// enqueue creates a run as queued and wakes this replica's worker, which
// claims it. A run whose input does not validate is created as failed: it is
// kept, and whoever waits for it learns why.
func (d *driver) enqueue(ctx context.Context, req enqueueRequest) (*runstore.Run, error) {
	if req.ID != "" {
		run, err := d.cfg.store.Get(ctx, req.ID)
		if err == nil {
			return run, nil
		}
		if !errors.Is(err, runstore.ErrNotFound) {
			return nil, err
		}
	}
	start, err := d.queuedRun(ctx, req)
	if err != nil {
		return nil, err
	}
	run := start.Run
	if err := d.cfg.store.Create(context.WithoutCancel(ctx), run, start.Events...); err != nil {
		return nil, d.storeFailure(ctx, run.Workflow, err)
	}
	if req.ParentID != "" {
		d.cfg.metrics.recordChild(ctx, run.Workflow)
	}
	d.created(ctx, run)
	return run, nil
}

// created counts a run created queued: one held, or one that failed at
// once; a queued one wakes this replica's worker.
func (d *driver) created(ctx context.Context, run *runstore.Run) {
	switch {
	case run.Status == runstore.StatusFailed:
		d.cfg.metrics.recordRun(ctx, run, runstore.StatusFailed, 0)
	case run.Held != "":
		d.cfg.metrics.recordHeld(ctx, run.Workflow)
	default:
		d.wakeWorker()
	}
}

// childRunIDs is the namespace of the IDs of child runs: a child's ID is
// derived from the call of the workflow step that starts it.
var childRunIDs = uuid.MustParse("6f0c3c1e-7c2b-4d0a-9a8e-2f1b5c7d9e41")

// startChild implements longRun: the child acts as the run's starter, in the
// run's namespace, one level deeper, and is dry when the run is.
func (c *checkpointer) startChild(ctx context.Context, st *runState, req childRequest) (*runstore.Run, error) {
	if st.Depth >= api.MaxChildDepth {
		return nil, fmt.Errorf("workflow %s is not started: child runs nest at most %d deep, and this run is %d deep (does a workflow start itself?)",
			req.workflow, api.MaxChildDepth, st.Depth)
	}
	if c.d.cfg.lookup == nil {
		return nil, api.NewWorkflowNotFoundError(req.workflow)
	}
	workflow, err := c.d.cfg.lookup(ctx, c.run.Namespace, req.workflow)
	if err != nil {
		return nil, err
	}
	id := uuid.NewString()
	if key, ok := idempotencyKey(ctx, req.step); ok {
		id = uuid.NewSHA1(childRunIDs, []byte(key)).String()
	}
	return c.d.enqueue(ctx, enqueueRequest{
		Workflow:  workflow,
		Input:     req.input,
		Subject:   req.subject,
		ParentID:  c.run.ID,
		Starter:   c.run.Starter,
		Namespace: c.run.Namespace,
		ID:        id,
		Depth:     st.Depth + 1,
		DryRun:    st.DryRun,
	})
}

// childRun implements longRun.
func (c *checkpointer) childRun(ctx context.Context, id string) (*runstore.Run, error) {
	return c.d.cfg.store.Get(ctx, id)
}
