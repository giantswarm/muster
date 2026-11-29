package runs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/call"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// isPrincipalError reports an error produced by muster's organization
// principal boundary (a permanent refusal or Dex unavailability) that a
// Procedure's own classify rules must not override.
func isPrincipalError(err error) bool {
	return err != nil && (call.IsRefusal(err) || errors.Is(err, api.ErrOrganizationPrincipalUnavailable))
}

func holdReason(listed, readOnly, trusted bool) string {
	switch {
	case !listed:
		return engine.HeldNotListed
	case !readOnly:
		return engine.HeldNotReadOnly
	case !trusted:
		return engine.HeldHintNotTrusted
	default:
		return engine.HeldNotReadOnly
	}
}

// call makes the action's call, or holds it in a dry run, and checkpoints
// the outcome. A transient failure changes nothing and is retried with the
// same key after a backoff.
func (c *Controller) call(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory,
	rev *engine.Revision, action engine.Action,
) (bool, Requeue, error) {
	server, toolName := splitTool(action.Tool)
	info, listed := c.cfg.Tools.Resolve(run.Namespace, server, toolName)
	dryRun := run.Status.Mode == musterv1alpha1.ProcedureModeDryRun
	if !listed && !dryRun {
		return c.unresolved(ctx, run, m, action, "step")
	}
	if req, ok, err := c.unblock(ctx, run, m, ReasonToolNotServed); !ok {
		return false, req, err
	}
	principal, hasPrincipal := c.cfg.Tools.Principal(run.Namespace)
	if dryRun {
		// A dry run holds what it cannot prove is a read, an unlisted tool
		// included, rather than waiting for a server to serve it.
		trusted := c.isTrustedServer(server)
		if !listed || !info.ReadOnly || !trusted || action.IsAsk() || action.IsStart() {
			held := engine.HeldCall{
				Server:      server,
				Listed:      listed,
				Destructive: info.IsDestructive(),
				Idempotent:  info.IsIdempotent(),
				Reason:      holdReason(listed, info.ReadOnly, trusted),
			}
			return c.checkpoint(ctx, run, m, engine.ApplyHeld(rev, engineRun(run), action, held, c.now()))
		}
	}
	if !hasPrincipal && run.Namespace != c.cfg.Namespace {
		return false, RequeueNone, fmt.Errorf("namespace %s has no organization principal configured", run.Namespace)
	}
	tt := &trackedTools{c: c, namespace: run.Namespace, asPrincipal: hasPrincipal}
	caller := call.Caller{Tool: tt, Fence: c.cfg.Fence, Pause: c.callPause}
	exposed := info.Exposed
	if action.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, action.Timeout)
		defer cancel()
	}
	message := ""
	res, err := caller.Call(ctx, call.Request{Tool: exposed, Args: action.Args, Key: action.Key, Classify: func(result call.Result) call.Result {
		if isPrincipalError(result.Err) {
			message = messageOf(result)
			return result
		}
		result.Class, message = action.Classify(result.Class, answerOf(result.Answer), messageOf(result))
		return result
	}})
	if err != nil {
		if errors.Is(err, call.ErrFenced) {
			logging.Debug(logSubsystem, "run %s: %v", keyOf(run), err)
			return false, RequeueNone, nil
		}
		return false, RequeueNone, fmt.Errorf("failed to call %s for run %s: %w", action.Tool, keyOf(run), err)
	}
	if res.Class == call.Transient {
		c.failed(kindRun, keyOf(run), errTransient,
			fmt.Errorf("the call %s of step %s failed %d times: %s", action.Tool, action.Step, res.Tries, message))
		return false, RequeueBackoff, nil
	}
	if tt.principal != "" {
		principal = tt.principal
	}
	out := engine.CallOutcome{
		Class: res.Class, Answer: answerOf(res.Answer), Message: message,
		Principal: principal, Args: action.Args,
	}
	return c.checkpoint(ctx, run, m, engine.ApplyCall(rev, engineRun(run), action, out, c.now()))
}

// unresolved holds a run whose step names a tool no server of its
// namespace serves now. The run says so in its Blocked condition, with
// reason ToolNotServed, and tries again after a backoff: the server may
// come (back), and the condition goes once the tool resolves.
func (c *Controller) unresolved(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory,
	action engine.Action, kind string,
) (bool, Requeue, error) {
	msg := fmt.Sprintf("tool %s of %s %s is not served in namespace %s; the run tries again until it is",
		action.Tool, kind, action.Step, run.Namespace)
	c.failed(kindRun, keyOf(run), errUnresolved, errors.New(msg))
	req, err := c.block(ctx, run, m, ReasonToolNotServed, msg)
	if err != nil || req == RequeueNow {
		return false, req, err
	}
	return false, RequeueBackoff, nil
}

// pollID names one wait of a run: its state, the attempt of that state and
// the step.
func pollID(a engine.Action) string {
	return fmt.Sprintf("%s/%d/%s/%v", a.State, a.Attempt, a.Step, a.Args)
}

// observe polls the action's observation when it is due and checkpoints a
// change; otherwise it schedules the run's wake for when it is. A wait this
// process has no schedule for is due at once.
func (c *Controller) observe(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory,
	rev *engine.Revision, action engine.Action,
) (bool, Requeue, error) {
	key := keyOf(run)
	if id := pollID(action); m.pollID != id {
		m.pollID, m.nextAt, m.lastPoll = id, time.Time{}, time.Time{}
	}
	now := c.now()
	if !action.Shared() && now.Before(m.nextAt) && (now.Before(action.Deadline) || m.lastPoll.After(action.Deadline) || m.lastPoll.Equal(action.Deadline)) {
		c.wakeAt(key, m, wakeTime(now, m.nextAt, action.Deadline))
		return false, RequeueNone, nil
	}
	if action.Tool != "" {
		// The read checks the tool's readOnlyHint; a tool no server serves
		// holds the run, as a call's does, and like every reader it tries
		// again on the shared clock.
		server, toolName := splitTool(action.Tool)
		if _, ok := c.cfg.Tools.Resolve(run.Namespace, server, toolName); !ok {
			wrote, req, err := c.unresolved(ctx, run, m, action, "wait")
			if err == nil && req == RequeueBackoff {
				m.nextAt, req = now.Add(DefaultPollInterval), RequeueNone
				c.wakeAt(key, m, wakeTime(now, m.nextAt, action.Deadline))
			}
			return wrote, req, err
		}
		if req, ok, err := c.unblock(ctx, run, m, ReasonToolNotServed); !ok {
			return false, req, err
		}
	}
	if err := c.cfg.Fence.Check(); err != nil {
		logging.Debug(logSubsystem, "run %s not polled: %v", key, err)
		return false, RequeueNone, nil
	}
	reading, err := c.read(ctx, run.Namespace, action, action.Deadline, run.Status.Mode == musterv1alpha1.ProcedureModeDryRun)
	now = c.now()
	if !reading.Started.IsZero() && reading.Started.Before(action.Deadline) && !now.Before(action.Deadline) {
		return false, RequeueNow, nil
	}
	m.lastPoll = now
	// A shared answer goes stale an interval after it was read.
	m.nextAt = reading.At.Add(reading.Interval)
	if !m.nextAt.After(now) {
		m.nextAt = now.Add(DefaultPollInterval)
	}
	var refused *triggers.SourceRefusedError
	if errors.As(err, &refused) {
		c.wakeAt(key, m, wakeTime(now, m.nextAt, action.Deadline))
	} else if !action.Shared() {
		c.wakeAt(key, m, wakeTime(now, m.nextAt, action.Deadline))
	} else if !m.sourceWake.IsZero() {
		c.wakeAt(key, m, m.sourceWake)
	}
	if err != nil {
		if !action.Shared() && call.IsRefusal(err) {
			// The answer to the run's own question is refused, for example
			// as not visible to muster: a refusal the run records, as a
			// call's, not a poll it tries again.
			c.failed(kindRun, key, errRefused, fmt.Errorf("the poll %s of wait %s was refused: %w", action.Tool, action.Step, err))
			st := engine.RefuseRead(rev, engineRun(run), action, err.Error(), now)
			meta.RemoveStatusCondition(&st.Conditions, ConditionSourceRefused)
			return c.checkpoint(ctx, run, m, st)
		}
		if !action.Shared() && ctx.Err() == nil {
			c.failed(kindRun, key, errPoll, fmt.Errorf("the poll %s of wait %s failed: %w", action.Tool, action.Step, err))
		}

		// The first failure marks the wait unobserved, a later one past
		// the deadline stalls it; others change nothing.
		st := engine.FailedObservation(rev, engineRun(run), action, reading.LastAnswer.IsZero(), now)
		if refused != nil {
			setCondition(&st.Conditions, ConditionSourceRefused, metav1.ConditionTrue, refused.Reason, refused.Error(), run.Generation, now)
		} else {
			meta.RemoveStatusCondition(&st.Conditions, ConditionSourceRefused)
		}
		if reading.Ref != "" {
			st.Wait.Ref = reading.Ref
			markFailure(st.Wait, reading)
			deps, _ := engine.WaitDependencies(rev, engineRun(run))
			setWaitReadings(st.Wait, deps, m.waitReadings)
			addInlineReadings(st.Wait, reading, rev, action)
		}
		return c.checkpoint(ctx, run, m, st)
	}
	action.HoldDeadline = !m.waitSourcesHealthy
	st, changed := engine.ApplyObservation(rev, engineRun(run), action, reading.Result, now)
	if meta.RemoveStatusCondition(&st.Conditions, ConditionSourceRefused) {
		changed = true
	}
	if w := st.Wait; w != nil && w.Since.Equal(&run.Status.Wait.Since) && w.On == action.Step && reading.Ref != "" {
		w.Ref = reading.Ref
		deps, _ := engine.WaitDependencies(rev, engineRun(run))
		setWaitReadings(w, deps, m.waitReadings)
		if m.waitSourceFailed {
			evaluated := engineRun(run)
			evaluated.Status = st
			st = engine.FailedObservation(rev, evaluated, action, false, now)
			w = st.Wait
		}
		addInlineReadings(w, reading, rev, action)
		changed = !equality.Semantic.DeepEqual(st, run.Status)
	}
	if !changed {
		return false, RequeueNone, nil
	}
	wrote, req, err := c.checkpoint(ctx, run, m, st)
	if !wrote {
		// The change isn't recorded: poll again on the next reconcile
		// rather than an interval later.
		m.nextAt = time.Time{}
	}
	return wrote, req, err
}

// wakeTime is when a wait polls next: at nextAt, or at its deadline if that
// comes first and is still ahead.
func wakeTime(now, nextAt, deadline time.Time) time.Time {
	if deadline.After(now) && deadline.Before(nextAt) {
		return deadline
	}
	return nextAt
}
