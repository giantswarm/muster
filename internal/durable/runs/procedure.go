package runs

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// ReconcileProcedure reconciles one Procedure: it compiles its generation
// and checks it against the open runs it would migrate, accepts it as the
// current revision (stored before the status names it) or says why not, and
// counts the open runs of each revision in use. Once a new revision is
// accepted, every open run of the Procedure is reconciled, since it may
// start or migrate; a blocked run is reconciled on every reconcile of its
// Procedure.
func (c *Controller) ReconcileProcedure(ctx context.Context, key types.NamespacedName) error {
	defer c.cfg.Track(TrackProcedure)()
	if !c.reconcilesNamespace(key.Namespace) {
		return nil
	}
	proc := &musterv1alpha1.Procedure{}
	if err := c.cfg.Client.Get(ctx, key, proc); err != nil {
		if apierrors.IsNotFound(err) {
			c.metrics.forgetProcedure(key)
			return nil
		}
		c.metrics.reconcileError(kindProcedure.String(), errGet)
		return fmt.Errorf("failed to read procedure %s: %w", key, err)
	}
	c.metrics.knowProcedure(key)
	runs, err := c.runsOf(ctx, proc)
	if err != nil {
		return err
	}
	open := openRuns(runs, proc)
	st := proc.Status.DeepCopy()
	st.ObservedGeneration = proc.Generation
	accepted, err := c.judge(ctx, proc, st, open)
	if err != nil {
		return err
	}
	st.Revisions = revisionCounts(st.CurrentRevision, open)
	if !equality.Semantic.DeepEqual(proc.Status, *st) {
		if err := c.cfg.Fence.Check(); err != nil {
			logging.Debug(logSubsystem, "procedure %s not written: %v", key, err)
			return nil
		}
		proc.Status = *st
		if err := c.cfg.Client.Status().Update(ctx, proc); err != nil {
			reason := errStatus
			if apierrors.IsConflict(err) {
				reason = errConflict
			}
			c.metrics.reconcileError(kindProcedure.String(), reason)
			return fmt.Errorf("failed to write the status of procedure %s: %w", key, err)
		}
	}
	if accepted {
		logging.Info(logSubsystem, "procedure %s: revision %d accepted", key, proc.Generation)
	}
	for i := range runs {
		r := &runs[i]
		if r.Status.Ended {
			continue
		}
		// Every open run may migrate to a newly accepted revision; a blocked
		// one may find what it waits for, such as a revision stored again.
		if accepted || meta.FindStatusCondition(r.Status.Conditions, ConditionBlocked) != nil {
			c.enqueue(item{kind: kindRun, key: keyOf(r)})
		}
	}
	return nil
}

// judge accepts the Procedure's generation into st, or sets the condition
// that says why it is refused. It reports whether it accepted a new
// revision.
func (c *Controller) judge(ctx context.Context, proc *musterv1alpha1.Procedure, st *musterv1alpha1.ProcedureStatus,
	open []engine.OpenRun,
) (bool, error) {
	now, gen := c.now(), proc.Generation
	rev, err := engine.Compile(proc.Name, string(proc.UID), gen, proc.Spec)
	if err != nil {
		setCondition(&st.Conditions, ConditionDefinitionRefused, metav1.ConditionTrue, engine.DefinitionReason(err), err.Error(), gen, now)
		meta.RemoveStatusCondition(&st.Conditions, ConditionMigrationRefused)
		return false, nil
	}
	meta.RemoveStatusCondition(&st.Conditions, ConditionDefinitionRefused)
	if err := engine.CheckMigration(rev, open); err != nil {
		setCondition(&st.Conditions, ConditionMigrationRefused, metav1.ConditionTrue, ReasonUnmappedState, err.Error(), gen, now)
		return false, nil
	}
	meta.RemoveStatusCondition(&st.Conditions, ConditionMigrationRefused)
	if c.revs.get(rev.ProcedureUID, gen) == nil {
		if err := c.cfg.Fence.Check(); err != nil {
			return false, nil
		}
		err := c.cfg.Revisions.Put(ctx, StoredRevision{
			Namespace: proc.Namespace, Procedure: proc.Name, ProcedureUID: rev.ProcedureUID, Generation: gen,
			Spec: proc.Spec, At: now,
		})
		if err != nil {
			c.metrics.reconcileError(kindProcedure.String(), errRevision)
			return false, fmt.Errorf("failed to store revision %d of procedure %s: %w", gen, keyOf(proc), err)
		}
		c.revs.add(rev)
	}
	setCondition(&st.Conditions, ConditionAccepted, metav1.ConditionTrue, ReasonAccepted,
		fmt.Sprintf("revision %d is current", gen), gen, now)
	accepted := st.CurrentRevision != gen
	st.CurrentRevision = gen
	return accepted, nil
}

// runsOf lists the runs of the Procedure.
func (c *Controller) runsOf(ctx context.Context, proc *musterv1alpha1.Procedure) ([]musterv1alpha1.ProcedureRun, error) {
	list := &musterv1alpha1.ProcedureRunList{}
	if err := c.cfg.Client.List(ctx, list, ctrlclient.InNamespace(proc.Namespace),
		ctrlclient.MatchingFields{musterv1alpha1.ProcedureRunProcedureField: proc.Name}); err != nil {
		c.metrics.reconcileError(kindProcedure.String(), errList)
		return nil, fmt.Errorf("failed to list the runs of procedure %s: %w", keyOf(proc), err)
	}
	return list.Items, nil
}

// openRuns are the runs that have not ended and are pinned to a revision of
// this Procedure, not of an earlier one of the same name.
func openRuns(runs []musterv1alpha1.ProcedureRun, proc *musterv1alpha1.Procedure) []engine.OpenRun {
	var out []engine.OpenRun
	for _, r := range runs {
		rev := r.Status.Revision
		if r.Status.Ended || rev == nil || rev.ProcedureUID != string(proc.UID) {
			continue
		}
		out = append(out, engine.OpenRun{Name: r.Name, Generation: rev.Generation, State: r.Status.State})
	}
	return out
}

// revisionCounts lists the current revision and every other one an open run
// uses, oldest first, with their open runs.
func revisionCounts(current int64, open []engine.OpenRun) []musterv1alpha1.ProcedureRevisionStatus {
	counts := map[int64]int{}
	if current > 0 {
		counts[current] = 0
	}
	for _, r := range open {
		counts[r.Generation]++
	}
	if len(counts) == 0 {
		return nil
	}
	out := make([]musterv1alpha1.ProcedureRevisionStatus, 0, len(counts))
	for _, gen := range slices.Sorted(maps.Keys(counts)) {
		out = append(out, musterv1alpha1.ProcedureRevisionStatus{Generation: gen, OpenRuns: counts[gen]})
	}
	return out
}

// procedureMode returns the effective mode of the Procedure's accepted
// current revision, or empty when none is accepted yet.
func (c *Controller) procedureMode(ctx context.Context, ns, name string) musterv1alpha1.ProcedureMode {
	proc := &musterv1alpha1.Procedure{}
	if err := c.cfg.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, proc); err != nil {
		return ""
	}
	if proc.Status.CurrentRevision == 0 {
		return ""
	}
	rev, ok, err := c.revision(ctx, string(proc.UID), proc.Status.CurrentRevision)
	if err != nil || !ok {
		return ""
	}
	if rev.Spec.Mode == "" {
		return musterv1alpha1.ProcedureModeDryRun
	}
	return rev.Spec.Mode
}
