package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/google/uuid"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// newRun builds the run req starts, queued, with its state and recorded
// input: its limits rendered from its input, and the subscription of its
// cancelWhen made, which it receives from its creation on. The run is dry
// when its workflow is, when req asks for it, or when its input passes
// _dryRun. A run whose input does not validate, or whose limits or
// subscription cannot be made, is built failed, with the events it is
// created with, and no state.
func (d *driver) newRun(ctx context.Context, req enqueueRequest) (*runstore.Run, *runState, map[string]interface{}, []runstore.Event, error) {
	if req.ID == "" {
		req.ID = uuid.NewString()
	}
	if req.Namespace == "" {
		req.Namespace = d.cfg.namespace
	}
	spec, err := json.Marshal(req.Workflow)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to keep the workflow's definition: %w", err)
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
	run.DryRun = req.Workflow.DryRun || req.DryRun || takeReservedFlag(args, api.DryRunArgKey)
	st, err := d.cfg.executor.begin(req.Workflow, args)
	recorded, redacted := recordedInput(req.Workflow, args)
	run.Input, run.Truncated = runstore.Cap(recorded)
	if err == nil {
		st.RunID, st.DryRun, st.Redacted, st.Depth = run.ID, run.DryRun, redacted, req.Depth
		err = d.prepare(ctx, run, req.Workflow, st)
	}
	if err != nil {
		run.Status, run.StartedAt, run.EndedAt, run.Error = runstore.StatusFailed, &now, &now, err.Error()
		run.Limits, run.Subscriptions = nil, nil
		return run, nil, recorded, []runstore.Event{d.event(run, runstore.EventStarted, nil), d.event(run, runstore.EventFailed, failureData(err.Error()))}, nil
	}
	return run, st, recorded, nil, nil
}

// queuedRun is the run req starts, queued (or failed), as a store creates
// it.
func (d *driver) queuedRun(ctx context.Context, req enqueueRequest) (runstore.Start, error) {
	run, st, recorded, events, err := d.newRun(ctx, req)
	if err != nil || st == nil {
		return runstore.Start{Run: run, Events: events}, err
	}
	if run.State, err = d.encodeState(st, recorded); err != nil {
		return runstore.Start{}, err
	}
	return runstore.Start{Run: run}, nil
}

// create creates a run of workflow with args as the caller of ctx, holding
// its lease, and returns it with its state and recorded input to drive. A
// run whose arguments do not validate is created as failed, and one a
// concurrency limit holds as queued: either is returned with its end and no
// state, as is a nil run the store could not create.
func (d *driver) create(ctx context.Context, workflow *api.Workflow, args map[string]interface{}) (*runstore.Run, *runState, map[string]interface{}, runEnd) {
	run, st, recorded, events, err := d.newRun(ctx, enqueueRequest{Workflow: workflow, Input: args, ParentID: runOf(ctx), DryRun: dryOf(ctx), Starter: starterOf(ctx)})
	if err != nil {
		return nil, nil, nil, runEnd{err: err, failed: true}
	}
	if st == nil {
		// Arguments that do not validate end the run before its first step.
		if err := d.cfg.store.Create(context.WithoutCancel(ctx), run, events...); err != nil {
			return nil, nil, nil, runEnd{err: d.storeFailure(ctx, workflow.Name, err), failed: true}
		}
		d.cfg.metrics.recordRun(ctx, run, runstore.StatusFailed, 0)
		return run, nil, nil, runEnd{err: errors.New(run.Error), failed: true, failure: run.Error}
	}
	if len(run.Limits) > 0 {
		return d.createAdmitted(ctx, run, workflow, st, recorded)
	}
	now := run.CreatedAt
	st.InFlight = len(workflow.Steps) > 0
	if run.State, err = d.encodeState(st, recorded); err != nil {
		return nil, nil, nil, runEnd{err: err, failed: true}
	}
	leaseUntil := now.Add(d.cfg.lease)
	run.Status, run.StartedAt, run.LeaseOwner, run.LeaseUntil = runstore.StatusRunning, &now, d.newLease(), &leaseUntil
	if err := d.cfg.store.Create(context.WithoutCancel(ctx), run, d.event(run, runstore.EventStarted, nil)); err != nil {
		return nil, nil, nil, runEnd{err: d.storeFailure(ctx, workflow.Name, err), failed: true}
	}
	return run, st, recorded, runEnd{}
}

// createAdmitted creates a run with limits as queued, for the store to admit
// it, and claims it to drive it inline once it is admitted. A run a limit
// holds is returned with its end, queued; the worker drives it once it is
// admitted. Until the caller claimed it, the run is due a lease later, so
// the worker leaves it to the caller.
func (d *driver) createAdmitted(ctx context.Context, run *runstore.Run, workflow *api.Workflow, st *runState, recorded map[string]interface{}) (*runstore.Run, *runState, map[string]interface{}, runEnd) {
	var err error
	if run.State, err = d.encodeState(st, recorded); err != nil {
		return nil, nil, nil, runEnd{err: err, failed: true}
	}
	due := run.CreatedAt.Add(d.cfg.lease)
	run.WakeAt = &due
	if err := d.cfg.store.Create(context.WithoutCancel(ctx), run); err != nil {
		return nil, nil, nil, runEnd{err: d.storeFailure(ctx, workflow.Name, err), failed: true}
	}
	if run.Held != "" {
		d.cfg.metrics.recordHeld(ctx, workflow.Name)
		return run, nil, nil, runEnd{queued: run.Held}
	}
	claimed, ok, err := d.cfg.store.ClaimRun(context.WithoutCancel(ctx), run.ID, d.newLease(), d.now(), d.cfg.lease)
	if err != nil || !ok {
		// The worker drives it.
		return run, nil, nil, runEnd{queued: "admitted, waiting for a replica to drive it"}
	}
	st.InFlight = len(workflow.Steps) > 0
	if claimed.State, err = d.encodeState(st, recorded); err == nil {
		_, err = d.cfg.store.Checkpoint(context.WithoutCancel(ctx), claimed.LeaseOwner, claimed, nil, []runstore.Event{d.event(claimed, runstore.EventStarted, nil)})
	}
	if err != nil {
		// Its lease expires, and a worker claims it, this replica's too.
		return claimed, nil, nil, runEnd{queued: "admitted, waiting for a replica to drive it"}
	}
	return claimed, st, recorded, runEnd{}
}

// prepare readies a run about to be created from st: the limits it counts
// against, its workflow's concurrency keys rendered from its input, and the
// subscription of its cancelWhen on an event.
func (d *driver) prepare(ctx context.Context, run *runstore.Run, workflow *api.Workflow, st *runState) error {
	execCtx := st.context()
	for i, c := range workflow.Concurrency {
		rendered, err := d.cfg.executor.template.RenderGoTemplate(c.Key, d.cfg.executor.templateContext(execCtx))
		if err != nil {
			return fmt.Errorf("concurrency[%d] key: %w", i, err)
		}
		if key := strings.TrimSpace(fmt.Sprint(rendered)); key != "" {
			run.Limits = append(run.Limits, runstore.Limit{Key: fmt.Sprintf("%d:%s", i, key), Max: c.Max})
		}
	}
	if cw := workflow.CancelWhen; cw != nil && cw.Event != nil {
		id, err := d.subscribe(ctx, run, cw.Event, execCtx)
		if err != nil {
			return fmt.Errorf("cancelWhen: %w", err)
		}
		st.CancelSubscription = id
		run.Subscriptions = []string{id}
	}
	return nil
}

// subscribe makes the subscription to event, its arguments rendered in
// execCtx, as run's starter in run's namespace, and returns its ID.
func (d *driver) subscribe(ctx context.Context, run *runstore.Run, event *api.WorkflowEvent, execCtx *executionContext) (string, error) {
	args, err := d.cfg.executor.resolveArguments(event.Arguments, execCtx)
	if err != nil {
		return "", fmt.Errorf("event %s: arguments: %w", event.Name, err)
	}
	// A wait or cancelWhen only reads: a dry run's shares a live run's.
	key, raw, err := runstore.SubscriptionKey(run.Namespace, run.Starter, event.Name, args, false)
	if err != nil {
		return "", fmt.Errorf("event %s: arguments: %w", event.Name, err)
	}
	sub := &runstore.Subscription{Key: key, Namespace: run.Namespace, Event: event.Name, Arguments: raw, Starter: run.Starter}
	if err := d.cfg.store.Subscribe(context.WithoutCancel(ctx), []*runstore.Subscription{sub}, d.now()); err != nil {
		return "", d.storeFailure(ctx, run.Workflow, err)
	}
	d.wakeWorker()
	return sub.ID, nil
}
