package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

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
	} else {
		req.ID = uuid.NewString()
	}
	if req.Namespace == "" {
		req.Namespace = d.cfg.namespace
	}
	spec, err := json.Marshal(req.Workflow)
	if err != nil {
		return nil, fmt.Errorf("failed to keep the workflow's definition: %w", err)
	}
	now := d.now()
	run := &runstore.Run{
		ID:        req.ID,
		Namespace: req.Namespace,
		Workflow:  req.Workflow.Name,
		Spec:      spec,
		Subject:   req.Subject,
		ParentID:  req.ParentID,
		Status:    runstore.StatusQueued,
		Starter:   req.Starter,
		CreatedAt: now,
	}
	args := maps.Clone(req.Input)
	if args == nil {
		args = map[string]interface{}{}
	}
	st, beginErr := d.cfg.executor.begin(req.Workflow, args)
	recorded, redacted := recordedInput(req.Workflow, args)
	run.Input, run.Truncated = runstore.Cap(recorded)
	var events []runstore.Event
	if beginErr != nil {
		run.Status, run.StartedAt, run.EndedAt, run.Error = runstore.StatusFailed, &now, &now, beginErr.Error()
		events = []runstore.Event{d.event(run, runstore.EventStarted, nil), d.event(run, runstore.EventFailed, failureData(beginErr.Error()))}
	} else {
		st.Redacted, st.Depth = redacted, req.Depth
		if run.State, err = d.encodeState(st, recorded); err != nil {
			return nil, err
		}
	}
	if err := d.cfg.store.Create(context.WithoutCancel(ctx), run, events...); err != nil {
		return nil, d.storeFailure(ctx, run.Workflow, err)
	}
	if req.ParentID != "" {
		d.cfg.metrics.recordChild(ctx, run.Workflow)
	}
	if beginErr != nil {
		d.cfg.metrics.recordRun(ctx, run.Workflow, runstore.StatusFailed, 0)
		return run, nil
	}
	d.wakeWorker()
	return run, nil
}

// childRunIDs is the namespace of the IDs of child runs: a child's ID is
// derived from the call of the workflow step that starts it.
var childRunIDs = uuid.MustParse("6f0c3c1e-7c2b-4d0a-9a8e-2f1b5c7d9e41")

// startChild implements longRun: the child acts as the run's starter, in the
// run's namespace, one level deeper.
func (c *checkpointer) startChild(ctx context.Context, st *runState, req childRequest) (*runstore.Run, error) {
	if st.Depth >= api.MaxChildDepth {
		return nil, fmt.Errorf("workflow %s is not started: child runs nest at most %d deep, and this run is %d deep (does a workflow start itself?)",
			req.workflow, api.MaxChildDepth, st.Depth)
	}
	if c.d.cfg.lookup == nil {
		return nil, api.NewWorkflowNotFoundError(req.workflow)
	}
	workflow, err := c.d.cfg.lookup(ctx, req.workflow)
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
	})
}

// childRun implements longRun.
func (c *checkpointer) childRun(ctx context.Context, id string) (*runstore.Run, error) {
	return c.d.cfg.store.Get(ctx, id)
}
