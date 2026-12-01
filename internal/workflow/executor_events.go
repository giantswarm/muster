package workflow

import (
	"context"
	"fmt"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
)

// Waits and cancelWhen on MCP events. The run subscribes, as its starter,
// to the event type with the arguments rendered from its state; every
// occurrence of the subscription is appended to the run as a delivered run
// event, which wakes it. A wait looks at the occurrences delivered after it
// began, cancelWhen at those delivered after the run was created.

// delivery is an occurrence a run received.
type delivery struct {
	// Seq is the sequence number of the delivered run event.
	Seq          int64
	Subscription string
	// Event is the occurrence as templates see it: eventId, name,
	// timestamp, data.
	Event map[string]interface{}
}

// eventRun is what a wait or cancelWhen on an event needs from the driver
// of its run.
type eventRun interface {
	// subscribe makes the subscription to event, its arguments rendered in
	// execCtx, as the run's starter, and returns its ID.
	subscribe(ctx context.Context, event *api.WorkflowEvent, execCtx *executionContext) (string, error)
	// deliveries reads the occurrences the run received after its
	// delivered run event afterSeq, in order.
	deliveries(ctx context.Context, afterSeq int64) ([]delivery, error)
}

// runEventWait runs a wait on an event: it subscribes when it begins, then
// looks at each occurrence delivered since, in order, until one for which
// until holds (any without until) or the deadline passed. Between looks it
// makes the run wait until its deadline; an occurrence wakes it. Its result
// is {satisfied, timedOut, checks, since, event}.
func (we *WorkflowExecutor) runEventWait(ctx context.Context, rt longRun, step api.WorkflowStep, progress **stepProgress, execCtx *executionContext, st *runState) (stepOutcome, error) {
	w := step.Wait
	er, ok := rt.(eventRun)
	if !ok {
		return stepOutcome{}, fmt.Errorf("step %s waits on an event, which only a workflow run does", step.ID)
	}
	now := rt.now()
	p := *progress
	if p == nil {
		timeout, err := time.ParseDuration(w.Timeout)
		if err != nil {
			return stepOutcome{}, fmt.Errorf("step %s: wait timeout: %w", step.ID, err)
		}
		// Only what is delivered from now on counts.
		if _, err := readNewDeliveries(ctx, er, st, st.DeliveredSeq); err != nil {
			return stepOutcome{}, fmt.Errorf("step %s: %w", step.ID, err)
		}
		id, err := er.subscribe(ctx, w.Event, execCtx)
		if err != nil {
			return stepOutcome{}, fmt.Errorf("step %s: %w", step.ID, err)
		}
		deadline := now.Add(timeout)
		p = &stepProgress{Since: &now, Deadline: &deadline, Subscription: id, DeliverySeq: st.DeliveredSeq}
		*progress = p
	}
	ds, err := readNewDeliveries(ctx, er, st, p.DeliverySeq)
	if err != nil {
		return stepOutcome{}, fmt.Errorf("step %s: %w", step.ID, err)
	}
	var matched map[string]interface{}
	for _, d := range ds {
		p.DeliverySeq = d.Seq
		if d.Subscription != p.Subscription {
			continue
		}
		p.Checks++
		holds, err := we.holdsFor(w.Until, d.Event, execCtx)
		if err != nil {
			return stepOutcome{}, fmt.Errorf("step %s: until: %w", step.ID, err)
		}
		if holds {
			matched = d.Event
			break
		}
	}
	if matched == nil && now.Before(*p.Deadline) {
		return stepOutcome{suspend: eventWaitSuspension(step, p)}, nil
	}
	*progress = nil
	return we.endEventWait(ctx, rt, step, p, matched, now, execCtx), nil
}

// readNewDeliveries reads the occurrences the run received after afterSeq
// and notes the last one read on st.
func readNewDeliveries(ctx context.Context, er eventRun, st *runState, afterSeq int64) ([]delivery, error) {
	ds, err := er.deliveries(ctx, afterSeq)
	if err != nil {
		return nil, err
	}
	if len(ds) > 0 {
		st.DeliveredSeq = max(st.DeliveredSeq, ds[len(ds)-1].Seq)
	}
	return ds, nil
}

// holdsFor renders until with .event the occurrence; an empty until holds.
func (we *WorkflowExecutor) holdsFor(until string, event map[string]interface{}, execCtx *executionContext) (bool, error) {
	if until == "" {
		return true, nil
	}
	local := &executionContext{
		input:        execCtx.input,
		variables:    execCtx.variables,
		results:      execCtx.results,
		templateVars: []string{},
		outer:        execCtx,
		event:        event,
	}
	rendered, err := we.template.RenderGoTemplate(until, we.templateContext(local))
	if err != nil {
		return false, err
	}
	return isConditionTrue(rendered), nil
}

// endEventWait records a wait on an event that is over: satisfied by
// event, or timed out when event is nil.
func (we *WorkflowExecutor) endEventWait(ctx context.Context, rt longRun, step api.WorkflowStep, p *stepProgress, event map[string]interface{}, now time.Time, execCtx *executionContext) stepOutcome {
	satisfied := event != nil
	result := map[string]interface{}{
		"satisfied": satisfied,
		"timedOut":  !satisfied,
		"checks":    p.Checks,
		"since":     p.Since.Format(time.RFC3339Nano),
	}
	if satisfied {
		result["event"] = event
	}
	execCtx.results[step.ID] = result
	record := stepMetadata{ID: step.ID, Status: statusCompleted, AllowFailure: step.AllowFailure,
		Output: api.OutputEnabled(step.Output, step.Store), StartedAt: p.Since, EndedAt: &now}
	if satisfied {
		execCtx.stepMetadata = append(execCtx.stepMetadata, record)
		return stepOutcome{}
	}
	rt.waitTimedOut(ctx)
	record.Status, record.Error = statusFailed, fmt.Sprintf("wait %s timed out after %s (%d occurrences of %s)", step.ID, step.Wait.Timeout, p.Checks, step.Wait.Event.Name)
	execCtx.stepMetadata = append(execCtx.stepMetadata, record)
	if step.AllowFailure {
		return stepOutcome{}
	}
	return failedLongStep(step.ID, record.Error, len(execCtx.stepMetadata)-1)
}

// eventWaitSuspension is how a wait on an event makes its run wait: until
// its deadline, or an occurrence.
func eventWaitSuspension(step api.WorkflowStep, p *stepProgress) *suspension {
	what := "event " + step.Wait.Event.Name
	if step.Wait.Until != "" {
		what += " for which its until condition holds"
	}
	return &suspension{wakeAt: p.Deadline, wait: api.WorkflowRunWait{
		Step: step.ID, For: what, Event: step.Wait.Event.Name, Deadline: p.Deadline,
	}}
}

// cancelOnEvent checks cancelWhen on an event: each occurrence delivered
// since the last check, in order, until one for which until holds. A run
// that has no subscription yet (one retried from before it had one)
// subscribes now.
func (c *checkpointer) cancelOnEvent(ctx context.Context, st *runState) (bool, error) {
	cw := c.workflow.CancelWhen
	if st.CancelSubscription == "" {
		id, err := c.subscribe(ctx, cw.Event, st.context())
		if err != nil {
			return false, err
		}
		st.CancelSubscription = id
		c.run.Subscriptions = st.subscriptions()
	}
	ds, err := readNewDeliveries(ctx, c, st, st.CancelSeq)
	if err != nil {
		return false, err
	}
	for _, d := range ds {
		st.CancelSeq = d.Seq
		if d.Subscription != st.CancelSubscription {
			continue
		}
		st.CancelChecks++
		holds, err := c.d.cfg.executor.holdsFor(cw.Until, d.Event, st.context())
		if err != nil {
			return false, err
		}
		if holds {
			return true, nil
		}
	}
	return false, nil
}
