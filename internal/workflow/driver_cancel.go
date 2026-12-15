package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// Cancelling a run: the cancel tool asks for it, and the workflow's
// cancelWhen decides it. Either way the run's open children are cancelled,
// then its onCancel steps run as its starter before it ends as cancelled.

// cancelRun asks to cancel an open run and its open children. A running run
// stops before its next step. A queued or waiting run ends at once, unless
// its workflow has onCancel steps: those run as its starter, so it is made
// due for a worker to claim and end. A run a concurrency limit holds ran
// nothing, and ends at once.
func (d *driver) cancelRun(ctx context.Context, id string) (*runstore.Run, error) {
	now := d.now()
	run, err := d.cfg.store.Update(ctx, id, func(r *runstore.Run) ([]runstore.Event, error) {
		switch {
		case r.Status.Ended():
			return nil, fmt.Errorf("workflow run %s already ended: it is %s", r.ID, r.Status)
		case r.Status == runstore.StatusRunning:
			r.CancelRequested = true
			return nil, nil
		case hasOnCancel(r.Spec) && r.Held == "":
			r.CancelRequested = true
			if r.WakeAt == nil || r.WakeAt.After(now) {
				r.WakeAt = &now
			}
			return nil, nil
		default:
			r.Status, r.CancelRequested, r.EndedAt, r.Error = runstore.StatusCancelled, true, &now, "cancelled while "+string(r.Status)
			r.WakeAt, r.LeaseOwner, r.LeaseUntil, r.State = nil, "", nil, nil
			return []runstore.Event{d.event(r, runstore.EventCancelled, nil)}, nil
		}
	})
	if err != nil {
		return nil, err
	}
	d.cancelChildren(ctx, run)
	if run.Status != runstore.StatusCancelled {
		d.wakeWorker()
		return run, nil
	}
	d.cfg.metrics.recordRun(ctx, run, runstore.StatusCancelled, 0)
	d.ends.broadcast()
	if run.ParentID != "" {
		// The cancel made the waiting parent due; it is claimed at once.
		d.wakeWorker()
	}
	return run, nil
}

// cancelChildren asks to cancel the open children of run, and theirs.
func (d *driver) cancelChildren(ctx context.Context, run *runstore.Run) {
	opts := runstore.ListOptions{Namespaces: []string{run.Namespace}, ParentID: run.ID, Limit: runstore.MaxListLimit}
	for {
		page, err := d.cfg.store.List(ctx, opts)
		if err != nil {
			logging.Warn("WorkflowRuns", "Failed to list the children of run %s to cancel them: %v", run.ID, err)
			return
		}
		for _, child := range page.Runs {
			if child.Status.Ended() || (child.CancelRequested && child.Status == runstore.StatusRunning) {
				continue
			}
			if _, err := d.cancelRun(ctx, child.ID); err != nil {
				logging.Debug("WorkflowRuns", "Child run %s of run %s was not cancelled: %v", child.ID, run.ID, err)
			}
		}
		if page.Next == "" {
			return
		}
		opts.After = page.Next
	}
}

// hasOnCancel reports whether a run's workflow spec has onCancel steps.
func hasOnCancel(spec json.RawMessage) bool {
	var wf struct {
		OnCancel []json.RawMessage `json:"onCancel"`
	}
	return json.Unmarshal(spec, &wf) == nil && len(wf.OnCancel) > 0
}

// cancelled finishes a cancelled run's end: its open children are
// cancelled, then its onCancel steps run, before it ends as cancelled.
func (d *driver) cancelled(ctx context.Context, c *checkpointer, st *runState, end runEnd) runEnd {
	d.cancelChildren(ctx, c.run)
	if len(c.workflow.OnCancel) == 0 || c.lost() {
		return end
	}
	execCtx := st.context()
	first := len(execCtx.stepMetadata)
	d.cfg.executor.runCleanup(withRunCalls(ctx, st), c.workflow.Name, "onCancel", c.workflow.OnCancel, execCtx)
	end.records = append(end.records, execCtx.stepMetadata[first:]...)
	return end
}

// checkCancelWhen checks the workflow's cancelWhen when a check is due: at
// the first step a replica runs of the run (it started or woke), and between
// steps once its interval passed since the last check. Its read steps' calls
// are named "cancelWhen.<step>_<check>"; one that fails counts as not
// holding. It returns the run's end when cancelWhen holds.
func (c *checkpointer) checkCancelWhen(ctx context.Context, st *runState) *runEnd {
	cw := c.workflow.CancelWhen
	if cw == nil {
		return nil
	}
	if cw.Event != nil {
		holds, err := c.cancelOnEvent(ctx, st)
		switch {
		case err != nil:
			err = fmt.Errorf("cancelWhen: %w", err)
			return &runEnd{err: err, failed: true, failure: err.Error()}
		case holds:
			failure := fmt.Sprintf("workflow run %s was cancelled: its cancelWhen held for an occurrence of %s", c.run.ID, cw.Event.Name)
			return &runEnd{err: errors.New(failure), cancelled: true, failure: failure}
		}
		return nil
	}
	now := c.d.now()
	interval := api.CheckInterval(cw.Every, len(cw.Steps) > 0)
	due := c.woke || st.CancelChecked == nil || !now.Before(st.CancelChecked.Add(interval))
	c.woke = false
	if !due {
		return nil
	}
	st.CancelChecked = &now
	st.CancelChecks++
	if err := c.d.readSignals(ctx, c.run.ID, st); err != nil {
		return &runEnd{err: err, failed: true, failure: err.Error()}
	}
	callCtx := withCallSuffix(withCallPrefix(withRunCalls(ctx, st), "cancelWhen."), "_"+strconv.Itoa(st.CancelChecks))
	execCtx := st.context()
	holds, records, stop, err := c.d.cfg.executor.check(callCtx, c.workflow.Name, cw.Steps, cw.Until, execCtx)
	if err != nil {
		err = fmt.Errorf("cancelWhen: %w", err)
		return &runEnd{err: err, failed: true, failure: err.Error(), records: records}
	}
	if stop != nil && stop.dry != nil {
		end := c.d.cfg.executor.stopped(c.workflow, execCtx, st, stop.dry, records)
		return &end
	}
	if !holds {
		return nil
	}
	failure := fmt.Sprintf("workflow run %s was cancelled: its cancelWhen held", c.run.ID)
	return &runEnd{err: errors.New(failure), cancelled: true, failure: failure, records: records}
}
