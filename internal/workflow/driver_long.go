package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// How a run waits: a step makes it wait (suspend), and a wake time, a
// signal, a child's end or a cancel makes it due again (wake), when a
// worker claims it like any due run.

// now implements longRun.
func (c *checkpointer) now() time.Time { return c.d.now() }

// refreshSignals implements longRun.
func (c *checkpointer) refreshSignals(ctx context.Context, st *runState) error {
	return c.d.readSignals(ctx, c.run.ID, st)
}

// waitTimedOut implements longRun.
func (c *checkpointer) waitTimedOut(ctx context.Context) {
	c.d.cfg.metrics.recordWaitTimeout(ctx, c.run.Workflow)
}

// subscribe implements eventRun.
func (c *checkpointer) subscribe(ctx context.Context, event *api.WorkflowEvent, execCtx *executionContext) (string, error) {
	return c.d.subscribe(ctx, c.run, event, execCtx)
}

// deliveries implements eventRun.
func (c *checkpointer) deliveries(ctx context.Context, afterSeq int64) ([]delivery, error) {
	return c.d.readDeliveries(ctx, c.run.ID, afterSeq)
}

// readDeliveries reads the occurrences run id received after its
// delivered run event afterSeq, in order.
func (d *driver) readDeliveries(ctx context.Context, id string, afterSeq int64) ([]delivery, error) {
	var out []delivery
	for {
		events, err := d.cfg.store.Events(ctx, runstore.EventFilter{
			RunID: id, AfterSeq: afterSeq, Types: []runstore.EventType{runstore.EventDelivered}, Limit: runstore.MaxListLimit,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to read the events delivered to workflow run %s: %w", id, err)
		}
		for _, e := range events {
			var data struct {
				Subscription string                 `json:"subscription"`
				Event        map[string]interface{} `json:"event"`
			}
			_ = json.Unmarshal(e.Data, &data)
			out = append(out, delivery{Seq: e.Seq, Subscription: data.Subscription, Event: data.Event})
			afterSeq = e.Seq
		}
		if len(events) < runstore.MaxListLimit {
			return out, nil
		}
	}
}

// readSignals reads into st the signals sent to run id since st last read
// them. A run's signals are its signalled events: a signal sent while a
// replica drives the run cannot be lost to that replica's next checkpoint.
func (d *driver) readSignals(ctx context.Context, id string, st *runState) error {
	for {
		events, err := d.cfg.store.Events(ctx, runstore.EventFilter{
			AfterSeq: st.SignalSeq, RunID: id, Types: []runstore.EventType{runstore.EventSignalled}, Limit: runstore.MaxListLimit,
		})
		if err != nil {
			return fmt.Errorf("failed to read the signals of workflow run %s: %w", id, err)
		}
		for _, e := range events {
			st.addSignal(e.Data, e.At, e.Seq)
		}
		if len(events) < runstore.MaxListLimit {
			return nil
		}
	}
}

// suspend keeps a run a step made wait: the rows of its steps so far, its
// state with what it waits for, and status waiting until its wake time. The
// run gives up its lease. What came while it still ran -- a signal, the end
// of the child it waits for, a cancel request -- wakes it at once.
func (d *driver) suspend(ctx context.Context, c *checkpointer, st *runState, end runEnd) runEnd {
	run := c.run
	if c.lost() {
		return end
	}
	wait := end.suspended.wait
	wake := cancelWhenBound(c.workflow, st, end.suspended.wakeAt)
	// A run that waits again for what it waited for -- a check that did not
	// hold -- adds no event.
	var events []runstore.Event
	if !sameWait(st.Waiting, &wait) {
		data, _ := runstore.Cap(wait)
		events = []runstore.Event{d.event(run, runstore.EventWaiting, data)}
	}
	st.Waiting, st.InFlight = &wait, false
	rows := c.rows(ctx, st, end.records, st.attempt())
	state, err := d.encodeState(st, c.recorded)
	if err != nil {
		return d.finish(ctx, c, st, runEnd{err: err, failed: true, failure: err.Error()})
	}
	run.State, run.Status, run.WakeAt, run.LeaseOwner, run.LeaseUntil = state, runstore.StatusWaiting, wake, "", nil
	run.Subscriptions = st.subscriptions()
	cancel, err := d.cfg.store.Checkpoint(context.WithoutCancel(ctx), d.cfg.owner, run, rows, events)
	switch {
	case errors.Is(err, runstore.ErrLeaseLost):
		return end
	case err != nil:
		// The run keeps its lease until it expires; a worker then claims it
		// and checks again.
		err = d.storeFailure(ctx, run.Workflow, err)
		return runEnd{err: err, failed: true, failure: err.Error()}
	}
	end.suspended.wakeAt = wake
	if cancel || d.wokenWhileRunning(ctx, run.ID, st) {
		d.wakeRun(ctx, run.ID)
	}
	return end
}

// sameWait reports whether a run waits for what it waited for before: the
// same step, for the same thing, until the same deadline.
func sameWait(before, now *api.WorkflowRunWait) bool {
	return before != nil && before.Step == now.Step && before.For == now.For && before.ChildRunID == now.ChildRunID &&
		((before.Deadline == nil) == (now.Deadline == nil)) && (before.Deadline == nil || before.Deadline.Equal(*now.Deadline))
}

// cancelWhenBound bounds a waiting run's wake time by the next check of
// the workflow's cancelWhen.
func cancelWhenBound(workflow *api.Workflow, st *runState, wake *time.Time) *time.Time {
	cw := workflow.CancelWhen
	if cw == nil || st.CancelChecked == nil {
		return wake
	}
	interval := api.CheckInterval(cw.Every, len(cw.Steps) > 0)
	if interval <= 0 {
		return wake
	}
	next := st.CancelChecked.Add(interval)
	if wake == nil || next.Before(*wake) {
		return &next
	}
	return wake
}

// wokenWhileRunning reports whether what wakes a waiting run came while the
// run still ran: a signal it has not read, or the end of the child it waits
// for. The signal or the child's end saw it running and woke nothing.
func (d *driver) wokenWhileRunning(ctx context.Context, id string, st *runState) bool {
	events, err := d.cfg.store.Events(ctx, runstore.EventFilter{
		AfterSeq: st.SignalSeq, RunID: id, Types: []runstore.EventType{runstore.EventSignalled}, Limit: 1,
	})
	if err != nil || len(events) > 0 {
		return true
	}
	if d.deliveredWhileRunning(ctx, id, st) {
		return true
	}
	if st.Waiting == nil || st.Waiting.ChildRunID == "" {
		return false
	}
	child, err := d.cfg.store.Get(ctx, st.Waiting.ChildRunID)
	return err != nil || child.Status.Ended()
}

// deliveredWhileRunning reports whether an occurrence of a subscription
// the run waits on, or its cancelWhen's, was delivered after the run last
// looked: the delivery saw it running and woke nothing.
func (d *driver) deliveredWhileRunning(ctx context.Context, id string, st *runState) bool {
	type watch struct {
		subscription string
		after        int64
	}
	watches := []watch{{st.CancelSubscription, st.CancelSeq}}
	if p := st.eventWait(); p != nil {
		watches = append(watches, watch{p.Subscription, p.DeliverySeq})
	}
	for _, w := range watches {
		if w.subscription == "" {
			continue
		}
		ds, err := d.readDeliveries(ctx, id, w.after)
		if err != nil {
			return true
		}
		for _, delivered := range ds {
			if delivered.Subscription == w.subscription {
				return true
			}
		}
	}
	return false
}

// wakeRun makes a waiting run due now and wakes this replica's worker. A run
// that does not wait is left as it is.
func (d *driver) wakeRun(ctx context.Context, id string) {
	now := d.now()
	_, err := d.cfg.store.Update(context.WithoutCancel(ctx), id, func(r *runstore.Run) ([]runstore.Event, error) {
		if r.Status == runstore.StatusWaiting && (r.WakeAt == nil || r.WakeAt.After(now)) {
			r.WakeAt = &now
		}
		return nil, nil
	})
	if err != nil && !errors.Is(err, runstore.ErrNotFound) {
		logging.Warn("WorkflowRuns", "Failed to wake run %s: %v", id, err)
	}
	d.wakeWorker()
}

// signal sends a signal to an open run the caller of ctx sees. The run
// keeps it as a signalled event and sees it as .signals.<name>; a waiting
// run wakes at once.
func (d *driver) signal(ctx context.Context, req *api.SignalWorkflowRunRequest) (*api.WorkflowRun, error) {
	if err := api.ValidateSignalName(req.Name); err != nil {
		return nil, err
	}
	if _, err := d.visibleRun(ctx, req.RunID); err != nil {
		return nil, err
	}
	payload, truncated := runstore.Cap(map[string]interface{}{"name": req.Name, "data": req.Data})
	if truncated {
		return nil, fmt.Errorf("the signal's data is larger than %d bytes", runstore.MaxPayloadBytes)
	}
	now := d.now()
	run, err := d.cfg.store.Update(ctx, req.RunID, func(r *runstore.Run) ([]runstore.Event, error) {
		if r.Status.Ended() {
			return nil, fmt.Errorf("workflow run %s already ended: it is %s, and takes no signal", r.ID, r.Status)
		}
		if r.Status == runstore.StatusWaiting && (r.WakeAt == nil || r.WakeAt.After(now)) {
			r.WakeAt = &now
		}
		return []runstore.Event{d.event(r, runstore.EventSignalled, payload)}, nil
	})
	if err != nil {
		return nil, err
	}
	d.cfg.metrics.recordSignal(ctx, run.Workflow)
	d.wakeWorker()
	return &api.WorkflowRun{WorkflowRunSummary: summaryOf(run)}, nil
}
