package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// Waiting for the tools of a resumed run.
const (
	// toolsRetry is how long a resumed run whose tools are missing waits
	// before it is tried again: after a restart, servers are still
	// connecting.
	toolsRetry = 10 * time.Second
	// toolsPatience is how long a resumed run waits for its tools in all
	// before it fails.
	toolsPatience = 5 * time.Minute
	// stopGrace bounds how long Stop waits for the runs it resumed.
	stopGrace = 10 * time.Second
)

// startWorker starts the worker that drives the runs due on this replica,
// and deletes runs past retention, until stopWorker.
func (d *driver) startWorker() {
	ctx, cancel := context.WithCancel(context.Background())
	// A wake not yet followed by a claim is work in flight: the harness's
	// idle check waits for the run it queued.
	unregister := clock.RegisterBusyProbe("workflow-runs", func() (bool, string) {
		return d.wakes.Load() > 0, "a queued workflow run is about to be claimed"
	})
	d.stop = func() {
		cancel()
		unregister()
	}
	d.done = make(chan struct{})
	go d.work(ctx)
}

// stopWorker stops claiming runs and waits a while for the runs this
// replica resumed. A run still going on then is left to its lease: another
// replica resumes it once the lease expires.
func (d *driver) stopWorker() {
	if d.stop == nil {
		return
	}
	d.stop()
	<-d.done
	d.subs.stopPolls()
	finished := make(chan struct{})
	go func() {
		d.resumes.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(stopGrace):
		logging.Warn("WorkflowRuns", "Stopped with workflow runs still running: their leases expire and another replica resumes them")
	}
}

// wakeWorker makes the worker look for due runs now rather than at its next
// poll: a run was queued on this replica.
func (d *driver) wakeWorker() {
	d.wakes.Add(1)
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// work claims due runs once per poll interval (give or take a fifth, so
// replicas do not poll in step) or when woken, and maintains the store. It
// reads the store's clock before its first claim, and every countInterval.
func (d *driver) work(ctx context.Context) {
	defer close(d.done)
	nextPrune, nextCount := d.now(), d.now()
	for {
		if !d.now().Before(nextCount) {
			d.syncClock(ctx)
			d.count(ctx)
			nextCount = d.now().Add(countInterval)
		}
		wakes := d.wakes.Load()
		d.claim(ctx)
		d.subs.tick(ctx)
		d.wakes.Add(-wakes)
		if now := d.now(); !now.Before(nextPrune) {
			d.prune(ctx)
			nextPrune = now.Add(pruneInterval)
		}
		jitter := time.Duration(float64(d.cfg.poll) * (0.8 + 0.4*rand.Float64())) //nolint:gosec // spreading polls needs no secure randomness
		timer := d.cfg.clock.NewTimer(jitter)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-d.wake:
			timer.Stop()
		case <-timer.C():
		}
	}
}

// claim leases as many due runs as this replica has room for and resumes
// each in its own goroutine.
func (d *driver) claim(ctx context.Context) {
	room := cap(d.slots) - len(d.slots)
	if room == 0 || !d.cfg.ready() {
		return // no tool can be called before the aggregator serves
	}
	claimed, err := d.cfg.store.Claim(ctx, d.newLease(), d.now(), d.cfg.lease, room, d.driven())
	if err != nil {
		logging.Warn("WorkflowRuns", "Failed to claim due workflow runs: %v", err)
		return
	}
	for _, c := range claimed {
		d.slots <- struct{}{}
		d.resumes.Add(1)
		done := clock.Track("workflow-run")
		release := d.drive(c.Run.ID)
		go func(c runstore.Claimed) {
			defer func() {
				release()
				<-d.slots
				d.resumes.Done()
				done()
			}()
			d.resume(context.WithoutCancel(ctx), c)
		}(c)
	}
}

// resume drives a run this replica claimed, as whoever started it, from the
// step its state names. A step a crash interrupted is repeated only when
// every tool it calls is read-only or idempotent, or the run is dry;
// otherwise the run fails as interrupted.
func (d *driver) resume(ctx context.Context, c runstore.Claimed) {
	run := c.Run
	logging.Info("WorkflowRuns", "Resuming run %s of workflow %s (was %s)", run.ID, run.Workflow, c.Was)
	var workflow api.Workflow
	if err := json.Unmarshal(run.Spec, &workflow); err != nil {
		d.fail(ctx, run, nil, nil, fmt.Sprintf("the run's workflow definition is unreadable: %v", err))
		return
	}
	st, err := decodeRunState(run.State)
	if err != nil {
		d.fail(ctx, run, &workflow, nil, err.Error())
		return
	}
	st.RunID, st.DryRun = run.ID, run.DryRun
	asStarter, actErr := actAs(ctx, run.Starter)
	if run.CancelRequested {
		d.endCancelled(ctx, asStarter, actErr, run, &workflow, st)
		return
	}
	if st.Redacted {
		d.fail(ctx, run, &workflow, st, "the run's input held a value for a sensitive argument, which muster does not keep, so the run cannot go on: start a new run")
		return
	}
	if actErr != nil {
		d.fail(ctx, run, &workflow, st, actErr.Error())
		return
	}
	if d.cfg.missingTools != nil {
		if missing := d.cfg.missingTools(asStarter, &workflow); len(missing) > 0 {
			d.awaitTools(ctx, run, st, missing)
			return
		}
	}
	// A dry run made no write a repeat could make twice.
	if st.InFlight && st.Next < len(workflow.Steps) && !st.DryRun {
		if reason := interrupted(d.cfg.toolHints(asStarter), workflow.Steps[st.Next]); reason != "" {
			d.failInterrupted(asStarter, run, &workflow, st, reason)
			return
		}
	}

	// A waiting run that woke goes on quietly: most wakes are a check that
	// does not hold, and the run waits again. What it does next -- wait for
	// something else, end -- is its next event.
	var events []runstore.Event
	switch {
	case c.Was == runstore.StatusQueued && st.StepSeq == 0 && st.Next == 0:
		events = []runstore.Event{d.event(run, runstore.EventStarted, nil)}
	case c.Was != runstore.StatusWaiting:
		events = []runstore.Event{d.event(run, runstore.EventResumed, nil)}
	}
	st.InFlight, st.WaitingForTools = st.Next < len(workflow.Steps), nil
	recorded := st.Input
	if run.State, err = d.encodeState(st, recorded); err != nil {
		d.fail(ctx, run, &workflow, st, err.Error())
		return
	}
	if _, err := d.cfg.store.Checkpoint(ctx, run.LeaseOwner, run, nil, events); err != nil {
		logging.Warn("WorkflowRuns", "Failed to resume run %s: %v", run.ID, err)
		return // its lease expires, and it is claimed again, by this replica too
	}
	d.execute(asStarter, run, &workflow, st, recorded, true)
}

// endCancelled ends a run cancelled while no replica ran it, before its next
// step: its open children are cancelled and its onCancel steps run as its
// starter (asStarter), unless muster cannot act as them any more (actErr).
func (d *driver) endCancelled(ctx, asStarter context.Context, actErr error, run *runstore.Run, workflow *api.Workflow, st *runState) {
	c := d.checkpointer(run, workflow, st.Input)
	end := runEnd{cancelled: true, failure: fmt.Sprintf("workflow run %s was cancelled", run.ID)}
	if actErr != nil {
		logging.Warn("WorkflowRuns", "Run %s of workflow %s is cancelled without its onCancel steps: %v", run.ID, run.Workflow, actErr)
		d.cancelChildren(ctx, run)
		d.finish(ctx, c, st, end)
		return
	}
	stopRenewing := d.renew(asStarter, c)
	end = d.cancelled(asStarter, c, st, end)
	stopRenewing()
	d.finish(asStarter, c, st, end)
}

// interrupted says why the step a crash interrupted cannot be repeated, ""
// when every tool it calls declares readOnlyHint or idempotentHint as the
// starter sees it (hints).
func interrupted(hints map[string]bool, step api.WorkflowStep) string {
	var unsafe []string
	for _, tool := range stepTools(step) {
		if h, ok := hints[tool]; !ok || !h {
			unsafe = append(unsafe, tool)
		}
	}
	if len(unsafe) == 0 {
		return ""
	}
	return fmt.Sprintf("step %s was interrupted: muster stopped while it ran, and it calls %s, which is neither read-only nor idempotent, so muster did not repeat it",
		step.ID, strings.Join(unsafe, ", "))
}

// toolHints maps the tools the caller of ctx sees to whether repeating a
// call is safe: the tool declares readOnlyHint or idempotentHint.
func toolHints(ctx context.Context) map[string]bool {
	if api.GetMetaToolsDataProvider() == nil {
		return nil
	}
	hints := map[string]bool{}
	for _, tool := range listTools(ctx) {
		a := tool.Annotations
		hints[tool.Name] = (a.ReadOnlyHint != nil && *a.ReadOnlyHint) || (a.IdempotentHint != nil && *a.IdempotentHint)
	}
	return hints
}

// stepTools are the tools a top-level step calls: its own, its condition's
// and those of its sub-steps. A child workflow step calls none: its child
// run's ID is derived from the step, so starting it again finds the child it
// started.
func stepTools(step api.WorkflowStep) []string {
	var tools []string
	for _, s := range api.StepToolSteps(step) {
		if s.Child {
			continue
		}
		if s.Tool != "" {
			tools = append(tools, s.Tool)
		}
		if s.Condition != nil && s.Condition.Tool != "" {
			tools = append(tools, s.Condition.Tool)
		}
	}
	return tools
}

// awaitTools puts back a run whose tools the starter cannot call yet, to
// be tried again after toolsRetry, and fails it once it waited for them
// longer than toolsPatience.
func (d *driver) awaitTools(ctx context.Context, run *runstore.Run, st *runState, missing []string) {
	now := d.now()
	if st.WaitingForTools == nil {
		st.WaitingForTools = &now
	}
	if now.Sub(*st.WaitingForTools) > toolsPatience {
		d.fail(ctx, run, nil, st, fmt.Sprintf("workflow %s is not available (missing required tools: %s)", run.Workflow, strings.Join(missing, ", ")))
		return
	}
	state, err := d.encodeState(st, st.Input)
	if err != nil {
		d.fail(ctx, run, nil, st, err.Error())
		return
	}
	wake, lease := now.Add(toolsRetry), run.LeaseOwner
	run.Status, run.State, run.WakeAt, run.LeaseOwner, run.LeaseUntil = runstore.StatusQueued, state, &wake, "", nil
	if _, err := d.cfg.store.Checkpoint(ctx, lease, run, nil, nil); err != nil {
		logging.Warn("WorkflowRuns", "Failed to put back run %s: %v", run.ID, err)
	}
}

// fail ends a claimed run as failed before any step ran on this replica.
func (d *driver) fail(ctx context.Context, run *runstore.Run, workflow *api.Workflow, st *runState, failure string) {
	logging.Warn("WorkflowRuns", "Run %s of workflow %s failed: %s", run.ID, run.Workflow, failure)
	if workflow == nil {
		workflow = &api.Workflow{Name: run.Workflow}
	}
	if st == nil {
		st = &runState{RunID: run.ID}
	}
	c := d.checkpointer(run, workflow, st.Input)
	c.good, _ = d.encodeState(st.settled(), st.Input)
	d.finish(ctx, c, st, runEnd{failed: true, failure: failure})
}

// failInterrupted ends a run whose interrupted step cannot be repeated as
// failed, after its onFailure steps ran as for any failed step.
func (d *driver) failInterrupted(ctx context.Context, run *runstore.Run, workflow *api.Workflow, st *runState, reason string) {
	logging.Warn("WorkflowRuns", "Run %s of workflow %s failed: %s", run.ID, run.Workflow, reason)
	c := d.checkpointer(run, workflow, st.Input)
	c.good, _ = d.encodeState(st.settled(), st.Input)
	execCtx := st.context()
	first := len(execCtx.stepMetadata)
	d.cfg.executor.runOnFailure(withRunCalls(ctx, st), workflow, execCtx)
	d.finish(ctx, c, st, runEnd{failed: true, failure: reason, records: execCtx.stepMetadata[first:]})
}

// prune deletes the runs that ended longer ago than the retention.
func (d *driver) prune(ctx context.Context) {
	deleted, err := d.cfg.store.Prune(ctx, d.now().Add(-d.cfg.retention))
	if err != nil {
		logging.Warn("WorkflowRuns", "Failed to delete workflow runs past retention: %v", err)
		return
	}
	if deleted > 0 {
		logging.Info("WorkflowRuns", "Deleted %d workflow run(s) past retention", deleted)
	}
	dropped, err := d.cfg.store.DropSubscriptions(ctx, d.now().Add(-subscriptionGrace))
	if err != nil {
		logging.Warn("WorkflowRuns", "Failed to drop unused event subscriptions: %v", err)
		return
	}
	if dropped > 0 {
		logging.Info("WorkflowRuns", "Dropped %d event subscription(s) no Workflow or open run uses", dropped)
	}
}

// count refreshes the gauge of open runs.
func (d *driver) count(ctx context.Context) {
	counts, err := d.cfg.store.OpenCounts(ctx)
	if err != nil {
		logging.Warn("WorkflowRuns", "Failed to count open workflow runs: %v", err)
		return
	}
	d.cfg.metrics.setOpenRuns(counts)
	subs, err := d.cfg.store.Subscriptions(ctx)
	if err != nil {
		logging.Warn("WorkflowRuns", "Failed to count event subscriptions: %v", err)
		return
	}
	d.cfg.metrics.setSubscriptions(subs)
}
