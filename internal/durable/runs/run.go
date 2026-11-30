package runs

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// maxSteps bounds the steps one reconcile takes, so a run whose steps all
// answer at once still gives the worker back now and then.
const maxSteps = 32

// ReconcileRun reconciles one ProcedureRun: it appends the history rows the
// run committed, starts it on its Procedure's current revision, migrates it
// to a newer revision that maps it, and takes its steps until it needs to
// wait or has ended. It schedules the run's next poll itself and says when
// else it wants to be called again.
func (c *Controller) ReconcileRun(ctx context.Context, key types.NamespacedName) (Requeue, error) {
	defer c.cfg.Track(TrackRun)()
	if key.Namespace == "" {
		return RequeueNone, nil
	}
	run := &musterv1alpha1.ProcedureRun{}
	if err := c.cfg.Client.Get(ctx, key, run); err != nil {
		if apierrors.IsNotFound(err) {
			c.forgetRun(key)
			return RequeueNone, nil
		}
		c.metrics.reconcileError(kindRun.String(), errGet)
		return RequeueNone, fmt.Errorf("failed to read run %s: %w", key, err)
	}
	m := c.memory(key, run.UID)
	if run.Status.HistorySeq < m.written {
		// A cached read from before this process's last write: acting on it
		// could make a call whose answer is recorded. The newer object's
		// event follows.
		return RequeueBackoff, nil
	}
	deleting := !run.DeletionTimestamp.IsZero()
	if !c.reconcilesNamespace(run.Namespace) {
		// Another muster may drive this namespace: leave every run alone
		// that anyone has started, written to or holds for deletion.
		if deleting || !untouched(run) {
			c.forgetRun(key)
			return RequeueNone, nil
		}
		return c.block(ctx, run, m, ReasonNoPrincipal,
			fmt.Sprintf("namespace %s has no organization principal configured; runs outside %s require one", run.Namespace, c.cfg.Namespace))
	}
	if deleting && (run.Status.Ended || run.Status.Revision == nil || !controllerutil.ContainsFinalizer(run, Finalizer)) {
		return c.finish(ctx, run, m)
	}
	if !controllerutil.ContainsFinalizer(run, Finalizer) {
		if req, ok, err := c.addFinalizer(ctx, run); !ok {
			return req, err
		}
	}
	if req, ok := c.flush(ctx, run, m); !ok {
		return req, nil
	}
	// A signal can keep arriving at an otherwise idle wait. Acknowledge its
	// flushed outbox even when the planner has no new checkpoint to write.
	if rows := run.Status.PendingHistory; len(rows) > 0 && rows[len(rows)-1].Kind == string(history.KindSignalled) {
		st := run.Status
		st.PendingHistory = nil
		if wrote, req, err := c.checkpoint(ctx, run, m, st); !wrote {
			return req, err
		}
	}
	c.metrics.observeRun(run)
	if run.Status.Ended {
		c.sources.retain(item{kindRun, key}, nil)
		c.stopWake(m)
		return RequeueNone, nil
	}
	rev, req, err := c.follow(ctx, run, m)
	if rev == nil {
		c.sources.retain(item{kindRun, key}, nil)
		return req, err
	}
	if deleting && !ownsWork(run, rev) {
		return c.finish(ctx, run, m)
	}
	// A deleted run that owns work is cancelled first: the finalizer holds
	// it until its tasks, children and onCancel calls are done.
	return c.advance(ctx, run, m, rev)
}

// addFinalizer adds the history finalizer, so deleting the run waits for its
// last rows.
func (c *Controller) addFinalizer(ctx context.Context, run *musterv1alpha1.ProcedureRun) (Requeue, bool, error) {
	if err := c.cfg.Fence.Check(); err != nil {
		return RequeueNone, false, nil
	}
	controllerutil.AddFinalizer(run, Finalizer)
	if err := c.cfg.Client.Update(ctx, run); err != nil {
		if apierrors.IsConflict(err) {
			return RequeueNow, false, nil
		}
		c.metrics.reconcileError(kindRun.String(), errFinalizer)
		return RequeueNone, false, fmt.Errorf("failed to add the finalizer to run %s: %w", keyOf(run), err)
	}
	return RequeueNone, true, nil
}

// finish lets a deleted run go once its rows are written.
func (c *Controller) finish(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory) (Requeue, error) {
	key := keyOf(run)
	if !controllerutil.ContainsFinalizer(run, Finalizer) {
		c.forgetRun(key)
		return RequeueNone, nil
	}
	if req, ok := c.flush(ctx, run, m); !ok {
		return req, nil
	}
	if err := c.cfg.Fence.Check(); err != nil {
		return RequeueNone, nil
	}
	controllerutil.RemoveFinalizer(run, Finalizer)
	if err := c.cfg.Client.Update(ctx, run); err != nil {
		switch {
		case apierrors.IsConflict(err):
			return RequeueNow, nil
		case apierrors.IsNotFound(err):
		default:
			c.metrics.reconcileError(kindRun.String(), errFinalizer)
			return RequeueNone, fmt.Errorf("failed to remove the finalizer from run %s: %w", key, err)
		}
	}
	c.forgetRun(key)
	return RequeueNone, nil
}

// follow returns the revision the run follows, starting the run on its
// Procedure's current revision first and migrating it to a newer one that
// maps it. It returns nil when the run can't go on now.
func (c *Controller) follow(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory) (*engine.Revision, Requeue, error) {
	proc, err := c.procedureOf(ctx, run)
	if err != nil {
		return nil, RequeueNone, err
	}
	if run.Status.Revision == nil {
		if wrote, req, err := c.start(ctx, run, m, proc); !wrote {
			return nil, req, err
		}
	}
	pin := run.Status.Revision
	rev, req, err := c.loadOrBlock(ctx, run, m, pin.ProcedureUID, pin.Generation)
	if rev == nil {
		return nil, req, err
	}
	if cur := c.currentRevision(ctx, proc, rev); cur != nil {
		if st, moved := engine.Migrate(rev, cur, engineRun(run), c.now()); moved {
			wrote, req, err := c.checkpoint(ctx, run, m, st)
			if !wrote {
				return nil, req, err
			}
			logging.Info(logSubsystem, "run %s migrated from revision %d to %d", keyOf(run), rev.Generation, cur.Generation)
			rev = cur
		}
	}
	if req, ok, err := c.unblock(ctx, run, m, ReasonNoPrincipal, ReasonProcedureNotFound, ReasonNoRevision, ReasonRevisionNotFound, ReasonRevisionInvalid); !ok {
		return nil, req, err
	}
	return rev, RequeueNone, nil
}

// unblock removes the run's Blocked condition when one of reasons set it,
// the reasons a caller just found gone. It reports false when that write
// didn't happen.
func (c *Controller) unblock(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory, reasons ...string) (Requeue, bool, error) {
	cond := meta.FindStatusCondition(run.Status.Conditions, ConditionBlocked)
	if cond == nil || !slices.Contains(reasons, cond.Reason) {
		return RequeueNone, true, nil
	}
	st := run.Status.DeepCopy()
	meta.RemoveStatusCondition(&st.Conditions, ConditionBlocked)
	wrote, req, err := c.checkpoint(ctx, run, m, *st)
	return req, wrote, err
}

// procedureOf returns the run's Procedure, nil when there is none.
func (c *Controller) procedureOf(ctx context.Context, run *musterv1alpha1.ProcedureRun) (*musterv1alpha1.Procedure, error) {
	proc := &musterv1alpha1.Procedure{}
	key := types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.Procedure}
	if err := c.cfg.Client.Get(ctx, key, proc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		c.metrics.reconcileError(kindRun.String(), errGet)
		return nil, fmt.Errorf("failed to read procedure %s of run %s: %w", key, keyOf(run), err)
	}
	return proc, nil
}

// start pins the run to its Procedure's current revision and enters the
// start state; a run whose Procedure has none is blocked until it has.
func (c *Controller) start(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory,
	proc *musterv1alpha1.Procedure,
) (bool, Requeue, error) {
	if proc == nil {
		req, err := c.block(ctx, run, m, ReasonProcedureNotFound,
			fmt.Sprintf("Procedure %s does not exist in namespace %s", run.Spec.Procedure, run.Namespace))
		return false, req, err
	}
	if proc.Status.CurrentRevision == 0 {
		req, err := c.block(ctx, run, m, ReasonNoRevision, fmt.Sprintf("Procedure %s has no accepted revision", proc.Name))
		return false, req, err
	}
	rev, req, err := c.loadOrBlock(ctx, run, m, string(proc.UID), proc.Status.CurrentRevision)
	if rev == nil {
		return false, req, err
	}
	return c.checkpoint(ctx, run, m, engine.Start(rev, engineRun(run), c.now()))
}

// loadOrBlock returns the compiled revision, or blocks the run when it is
// not stored or no longer compiles.
func (c *Controller) loadOrBlock(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory,
	uid string, generation int64,
) (*engine.Revision, Requeue, error) {
	rev, ok, err := c.revision(ctx, uid, generation)
	var invalid errRevisionInvalid
	switch {
	case errors.As(err, &invalid):
		req, err := c.block(ctx, run, m, ReasonRevisionInvalid, invalid.Error())
		return nil, req, err
	case err != nil:
		c.failed(kindRun, keyOf(run), errRevision, err)
		return nil, RequeueBackoff, nil
	case !ok:
		req, err := c.block(ctx, run, m, ReasonRevisionNotFound,
			fmt.Sprintf("revision %d of Procedure %s is not stored", generation, run.Spec.Procedure))
		return nil, req, err
	}
	return rev, RequeueNone, nil
}

// currentRevision returns the Procedure's current revision when it is a
// newer revision of the same Procedure than rev; nil otherwise.
func (c *Controller) currentRevision(ctx context.Context, proc *musterv1alpha1.Procedure, rev *engine.Revision) *engine.Revision {
	if proc == nil || string(proc.UID) != rev.ProcedureUID || proc.Status.CurrentRevision <= rev.Generation {
		return nil
	}
	cur, ok, err := c.revision(ctx, rev.ProcedureUID, proc.Status.CurrentRevision)
	if err != nil || !ok {
		logging.Warn(logSubsystem, "revision %d of procedure %s can't be loaded to migrate to (stored: %t): %v",
			proc.Status.CurrentRevision, keyOf(proc), ok, err)
		return nil
	}
	return cur
}

// advance takes the run's steps until it needs to wait, has ended, or a
// step can't be taken now.
func (c *Controller) advance(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory, rev *engine.Revision) (Requeue, error) {
	ctx, reader := readingFor(ctx, item{kindRun, keyOf(run)})
	defer func() { c.sources.retain(reader.owner, reader.seen) }()
	for range maxSteps {
		clear(reader.seen)
		clear(reader.deadlines)
		if run.Status.Ended {
			c.stopWake(m)
			if !run.DeletionTimestamp.IsZero() {
				return c.finish(ctx, run, m)
			}
			return RequeueNone, nil
		}
		if reason := cancelReason(run); reason != "" && run.Status.CancelReason == "" {
			wrote, req, err := c.checkpoint(ctx, run, m, engine.Cancel(rev, engineRun(run), reason, c.now()))
			if !wrote {
				return req, err
			}
			continue
		}
		if meta.IsStatusConditionTrue(run.Status.Conditions, "Bug") {
			c.stopWake(m)
			return RequeueNone, nil
		}
		{
			wrote, req, err := c.refreshSources(ctx, run, m, rev)
			if req != RequeueNone || err != nil {
				return req, err
			}
			if wrote {
				continue
			}
			if run.Status.Leaving == nil && len(run.Status.Children) > 0 {
				wrote, req, err = c.syncChildren(ctx, run, m, rev, false)
				if req != RequeueNone || err != nil {
					return req, err
				}
				if wrote {
					continue
				}
			}
		}
		action, err := engine.Next(rev, engineRun(run))
		if err != nil {
			return c.block(ctx, run, m, ReasonInvalidStatus, err.Error())
		}
		reasons := []string{ReasonInvalidStatus}
		if action.Kind != engine.Call && (action.Kind != engine.Observe || action.Tool == "") {
			// Only a step that calls or polls a tool is held by it not being
			// served; the run has moved past one that was.
			reasons = append(reasons, ReasonToolNotServed)
		}
		if run.Status.Admission == nil || action.Queue == "" || action.Queue == run.Status.Admission.Queue {
			reasons = append(reasons, "QueueMismatch")
		}
		if req, ok, err := c.unblock(ctx, run, m, reasons...); !ok {
			return req, err
		}
		var (
			wrote bool
			req   Requeue
		)
		switch action.Kind {
		case engine.None:
			if !m.sourceWake.IsZero() {
				c.wakeAt(keyOf(run), m, m.sourceWake)
			}
			return RequeueNone, nil
		case engine.Settle:
			wrote, req, err = c.checkpoint(ctx, run, m, engine.SettleRun(rev, engineRun(run), c.now()))
		case engine.Child:
			wrote, req, err = c.child(ctx, run, m, rev, action)
		case engine.CancelChildren:
			wrote, req, err = c.syncChildren(ctx, run, m, rev, true)
		case engine.SampleDeadline:
			wrote, req, err = c.sample(ctx, run, m, rev, action)
		case engine.Call:
			wrote, req, err = c.call(ctx, run, m, rev, action)
		case engine.Admit, engine.Release:
			wrote, req, err = c.admissionStep(ctx, run, m, rev, action)
		case engine.Observe:
			wrote, req, err = c.observe(ctx, run, m, rev, action)
		}
		if !wrote {
			return req, err
		}
	}
	return RequeueNow, nil
}
