package runs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

const (
	// parentLabel names a child run's parent, hashed when it is too long.
	parentLabel = "muster.giantswarm.io/parent"
	// CancelAnnotation on a run asks muster to cancel it, with the value as
	// the reason: its tasks, then its children, then its onCancel calls.
	CancelAnnotation = "muster.giantswarm.io/cancel-reason"
	// deletedReason is the reason a deleted run is cancelled with.
	deletedReason = "run deleted"
)

// cancelReason is why the run is to be cancelled: its deletion, or the
// reason its CancelAnnotation gives; empty for neither.
func cancelReason(run *v1.ProcedureRun) string {
	if !run.DeletionTimestamp.IsZero() {
		return deletedReason
	}
	return run.Annotations[CancelAnnotation]
}

// ownsWork says whether a run must cancel something before it goes: a
// task, a frozen start, a child or the Procedure's onCancel calls.
func ownsWork(run *v1.ProcedureRun, rev *engine.Revision) bool {
	st := run.Status
	return len(st.Tasks) > 0 || st.PendingCall != nil || len(st.Children) > 0 || st.Leaving != nil || len(rev.Spec.OnCancel) > 0
}

func (c *Controller) child(ctx context.Context, parent *v1.ProcedureRun, m *runMemory, rev *engine.Revision, a engine.Action) (bool, Requeue, error) {
	raw, err := json.Marshal(a.Args["input"])
	if err != nil {
		return false, RequeueNone, err
	}
	label := parent.Name
	if len(label) > 63 {
		label = fmt.Sprintf("%x", sha256.Sum256([]byte(parent.Name)))[:63]
	}
	owner := metav1.NewControllerRef(parent, v1.GroupVersion.WithKind(v1.KindProcedureRun))
	owner.BlockOwnerDeletion = nil
	child := &v1.ProcedureRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       parent.Namespace,
			Name:            a.ChildName,
			Labels:          map[string]string{parentLabel: label},
			OwnerReferences: []metav1.OwnerReference{*owner},
		},
		Spec: v1.ProcedureRunSpec{
			Procedure: a.Tool,
			Subject:   a.Args["subject"].(string),
			Args:      &ext.JSON{Raw: raw},
			DryRun:    parent.Status.Mode == v1.ProcedureModeDryRun,
		},
	}
	triggers.MarkStarted(child, c.now())
	if err := c.cfg.Fence.Check(); err != nil {
		return false, RequeueNone, nil
	}
	if err := c.cfg.Client.Create(ctx, child); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return false, RequeueNone, err
		}
		if err = c.cfg.Client.Get(ctx, keyOf(child), child); err != nil {
			return false, RequeueNone, err
		}
		if !metav1.IsControlledBy(child, parent) {
			return false, RequeueNone, fmt.Errorf("child %s belongs to another parent", child.Name)
		}
	}
	return c.checkpoint(ctx, parent, m, engine.ChildCreated(rev, engineRun(parent), a, c.now()))
}

func (c *Controller) syncChildren(ctx context.Context, parent *v1.ProcedureRun, m *runMemory, rev *engine.Revision, cancel bool) (bool, Requeue, error) {
	current := engineRun(parent)
	for _, id := range slices.Sorted(maps.Keys(parent.Status.Children)) {
		var views []any
		for _, name := range parent.Status.Children[id] {
			var child v1.ProcedureRun
			if err := c.cfg.Client.Get(ctx, types.NamespacedName{Namespace: parent.Namespace, Name: name}, &child); err != nil {
				if cancel && apierrors.IsNotFound(err) {
					continue
				}
				return false, RequeueBackoff, err
			}
			if !metav1.IsControlledBy(&child, parent) {
				return false, RequeueNone, fmt.Errorf("child %s belongs to another parent", name)
			}
			if cancel {
				if child.Status.Ended || child.Annotations[CancelAnnotation] != "" {
					continue
				}
				base := child.DeepCopy()
				if child.Annotations == nil {
					child.Annotations = map[string]string{}
				}
				child.Annotations[CancelAnnotation] = parent.Status.CancelReason
				if err := c.cfg.Fence.Check(); err != nil {
					return false, RequeueNone, nil
				}
				if err := c.cfg.Client.Patch(ctx, &child, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
					return false, RequeueBackoff, err
				}
				continue
			}
			st := child.Status
			views = append(views, map[string]any{"name": name, "state": st.State, "ended": st.Ended, "outcome": st.Outcome, "visited": st.Visited, "wait": st.Wait, "input": child.Spec.Args, "results": st.Results})
		}
		if !cancel {
			current.Status = engine.ChildViews(rev, current, id, views, c.now())
		}
	}
	if cancel {
		current.Status = engine.ChildrenCancelled(rev, current, c.now())
	}
	if current.Status.HistorySeq != parent.Status.HistorySeq {
		return c.checkpoint(ctx, parent, m, current.Status)
	}
	return false, RequeueNone, nil
}
