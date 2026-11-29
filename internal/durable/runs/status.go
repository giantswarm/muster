package runs

import (
	"context"
	"fmt"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// The conditions the controller sets, and their reasons.
const (
	// ConditionBlocked: the run can't proceed and says why.
	ConditionBlocked = "Blocked"
	// ConditionSourceRefused: an observation source's tool is not read-only
	// or its readOnlyHint is not trusted in a dry run.
	ConditionSourceRefused = "SourceRefused"
	// ConditionSourceNotServed: a source the run's state reads, a named
	// observation or a task's follow, names a tool no server serves now.
	ConditionSourceNotServed = "SourceNotServed"
	// ConditionAccepted: the Procedure's currentRevision is accepted.
	ConditionAccepted = "Accepted"
	// ConditionDefinitionRefused: the Procedure's generation doesn't compile.
	ConditionDefinitionRefused = "DefinitionRefused"
	// ConditionMigrationRefused: the Procedure's generation would strand
	// open runs in states its migration doesn't map.
	ConditionMigrationRefused = "MigrationRefused"

	ReasonProcedureNotFound = "ProcedureNotFound"
	ReasonNoRevision        = "NoAcceptedRevision"
	ReasonRevisionNotFound  = "RevisionNotFound"
	ReasonRevisionInvalid   = "RevisionInvalid"
	ReasonInvalidStatus     = "InvalidStatus"
	ReasonNoPrincipal       = "NoOrganizationPrincipal"
	ReasonAccepted          = "Accepted"
	ReasonInvalid           = "Invalid"
	ReasonUnmappedState     = "UnmappedState"
	// ReasonToolNotServed: a step's or a source's tool is not served now;
	// the run tries again and the condition goes once it is.
	ReasonToolNotServed = "ToolNotServed"
)

// The reasons of muster_procedure_reconcile_errors_total.
const (
	errGet        = "get"
	errList       = "list"
	errHistory    = "history"
	errStatus     = "status"
	errConflict   = "conflict"
	errFinalizer  = "finalizer"
	errRevision   = "revision"
	errUnresolved = "unresolved"
	errTransient  = "transient"
	errPoll       = "poll"
	errRefused    = "refused"
	errBlocked    = "blocked"
)

func engineRun(run *musterv1alpha1.ProcedureRun) engine.Run {
	return engine.Run{
		CancelRequest: cancelReason(run),
		DryRun:        run.Spec.DryRun, Namespace: run.Namespace, Input: run.Spec.Args,
		Queue: run.Spec.Queue, Fields: run.Spec.Fields,
		UID: string(run.UID), Subject: run.Spec.Subject, Status: run.Status,
	}
}

func keyOf(obj metav1.Object) types.NamespacedName {
	return types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}
}

// untouched reports whether no writer has started the run: it has no
// finalizer and nothing in its status.
func untouched(run *musterv1alpha1.ProcedureRun) bool {
	return len(run.Finalizers) == 0 && equality.Semantic.DeepEqual(run.Status, musterv1alpha1.ProcedureRunStatus{})
}

// failed counts an error of a reconcile and logs it.
func (c *Controller) failed(kind itemKind, key types.NamespacedName, reason string, err error) {
	c.metrics.reconcileError(kind.String(), reason)
	logging.Warn(logSubsystem, "%s %s: %s: %v", kind, key, reason, err)
}

// checkpoint writes st as the run's status, unless it is what the run has,
// and appends the history rows it commits. It reports whether it wrote; run
// then holds the object the write returned.
func (c *Controller) checkpoint(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory,
	st musterv1alpha1.ProcedureRunStatus,
) (bool, Requeue, error) {
	if st.Ended {
		// What a run waited for no longer holds it once it has ended.
		if cond := meta.FindStatusCondition(st.Conditions, ConditionBlocked); cond != nil && cond.Reason == ReasonToolNotServed {
			st.Conditions = slices.Clone(st.Conditions)
			meta.RemoveStatusCondition(&st.Conditions, ConditionBlocked)
		}
		if meta.FindStatusCondition(st.Conditions, ConditionSourceNotServed) != nil {
			st.Conditions = slices.Clone(st.Conditions)
			meta.RemoveStatusCondition(&st.Conditions, ConditionSourceNotServed)
		}
	}
	if equality.Semantic.DeepEqual(run.Status, st) {
		return false, RequeueNone, nil
	}
	if err := c.cfg.Fence.Check(); err != nil {
		logging.Debug(logSubsystem, "run %s not written: %v", keyOf(run), err)
		return false, RequeueNone, nil
	}
	next := run.DeepCopy()
	next.Status = st
	next.Status.PendingHistory = unflushed(st.PendingHistory, m.flushed)
	if err := c.cfg.Client.Status().Update(ctx, next); err != nil {
		switch {
		case apierrors.IsConflict(err):
			c.metrics.reconcileError(kindRun.String(), errConflict)
			return false, RequeueNow, nil
		case apierrors.IsNotFound(err):
			return false, RequeueNone, nil
		}
		c.metrics.reconcileError(kindRun.String(), errStatus)
		return false, RequeueNone, fmt.Errorf("failed to write the status of run %s: %w", keyOf(run), err)
	}
	if !meta.IsStatusConditionTrue(run.Status.Conditions, "Bug") && meta.IsStatusConditionTrue(next.Status.Conditions, "Bug") {
		c.metrics.bugs.Add(ctx, 1, metric.WithAttributes(attribute.String("procedure", run.Spec.Procedure)))
	}
	if delta := next.Status.HeldWrites - run.Status.HeldWrites; delta > 0 {
		c.metrics.heldWrites.Add(ctx, int64(delta), metric.WithAttributes(
			attribute.String("namespace", run.Namespace),
			attribute.String("procedure", run.Spec.Procedure),
			attribute.String("mode", string(next.Status.Mode)),
		))
	}
	c.metrics.left(run, &next.Status)
	*run = *next
	m.written = run.Status.HistorySeq
	c.metrics.observeRun(run)
	if req, ok := c.flush(ctx, run, m); !ok {
		return false, req, nil
	}
	return true, RequeueNone, nil
}

// unflushed returns the rows after seq.
func unflushed(rows []musterv1alpha1.ProcedureRunHistoryEntry, seq int64) []musterv1alpha1.ProcedureRunHistoryEntry {
	var out []musterv1alpha1.ProcedureRunHistoryEntry
	for _, r := range rows {
		if r.Seq > seq {
			out = append(out, r)
		}
	}
	return out
}

// flush appends the run's pending rows this process has not confirmed
// written. It reports false when the append failed: the run must not move
// on until it succeeds.
func (c *Controller) flush(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory) (Requeue, bool) {
	pending := unflushed(run.Status.PendingHistory, m.flushed)
	if len(pending) == 0 {
		return RequeueNone, true
	}
	st := run.Status
	st.PendingHistory = pending
	entries := engine.HistoryEntries(string(run.UID), run.Namespace, run.Name, run.Spec.Procedure, st)
	if err := c.cfg.History.Append(ctx, entries...); err != nil {
		c.failed(kindRun, keyOf(run), errHistory, err)
		return RequeueBackoff, false
	}
	m.flushed = pending[len(pending)-1].Seq
	return RequeueNone, true
}

// block sets the run's Blocked condition, writing only when it changed. The
// run waits for an event of its Procedure.
func (c *Controller) block(ctx context.Context, run *musterv1alpha1.ProcedureRun, m *runMemory, reason, message string) (Requeue, error) {
	st := run.Status.DeepCopy()
	if setCondition(&st.Conditions, ConditionBlocked, metav1.ConditionTrue, reason, message, run.Generation, c.now()) {
		c.metrics.reconcileError(kindRun.String(), errBlocked)
		logging.Info(logSubsystem, "run %s is blocked: %s", keyOf(run), message)
	}
	_, req, err := c.checkpoint(ctx, run, m, *st)
	return req, err
}

// setCondition sets a condition on conds, keeping its transition time while
// its status stays, and reports whether anything changed.
func setCondition(conds *[]metav1.Condition, typ string, status metav1.ConditionStatus, reason, message string,
	generation int64, now time.Time,
) bool {
	return meta.SetStatusCondition(conds, metav1.Condition{
		Type: typ, Status: status, Reason: reason, Message: message, ObservedGeneration: generation,
		LastTransitionTime: metav1.NewTime(now.UTC().Truncate(time.Second)),
	})
}
