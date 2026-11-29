package runs

import (
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Only changes to queue inputs trigger another evaluation. In particular a
// run copying its hold from the ledger must not feed back into admission.
func (c *Controller) admissionEvent(old, run *api.ProcedureRun) {
	a := run.Status.Admission
	if old != nil && old.Status.Admission != nil && (a == nil || old.Status.Admission.Queue != a.Queue) {
		c.enqueue(item{kindQueue, types.NamespacedName{Namespace: run.Namespace, Name: old.Status.Admission.Queue}})
	}
	if a != nil {
		changed := old == nil || old.Status.Admission == nil || old.Status.Ended != run.Status.Ended || old.DeletionTimestamp.IsZero() != run.DeletionTimestamp.IsZero()
		if !changed {
			prev := old.Status.Admission
			changed = prev.Queue != a.Queue || prev.Released != a.Released || !a.Admitted && !equality.Semantic.DeepEqual(prev.QueueEntry, a.QueueEntry)
		}
		if changed {
			c.enqueue(item{kindQueue, types.NamespacedName{Namespace: run.Namespace, Name: a.Queue}})
		}
	}
	if old == nil || old.Status.Ended != run.Status.Ended || old.DeletionTimestamp.IsZero() != run.DeletionTimestamp.IsZero() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for key, rs := range c.reservations {
			if key.Namespace != run.Namespace {
				continue
			}
			for _, r := range rs {
				if r.Procedure == run.Spec.Procedure && r.Value == run.Spec.Subject {
					c.enqueue(item{kindQueue, key})
					break
				}
			}
		}
	}
}

// Wake the affected runs after the ledger commit, including on informer
// replay after a crash between that commit and a run's checkpoint.
func (c *Controller) queueEvent(oldObj, obj any) {
	q, _ := object(obj).(*api.Queue)
	old, _ := object(oldObj).(*api.Queue)
	deleted := q == nil
	if q == nil {
		if old == nil {
			return
		}
		q = old
		old = nil
	}
	if !c.reconcilesNamespace(q.Namespace) {
		return
	}
	if old != nil && old.ResourceVersion == q.ResourceVersion {
		return
	}
	c.mu.Lock()
	if len(q.Status.Reservations) == 0 || deleted {
		delete(c.reservations, keyOf(q))
	} else {
		if c.reservations == nil {
			c.reservations = map[types.NamespacedName][]api.QueueReservation{}
		}
		c.reservations[keyOf(q)] = q.Status.Reservations
	}
	c.mu.Unlock()
	if old == nil || old.Generation != q.Generation || old.Status.LedgerVersion != q.Status.LedgerVersion {
		c.enqueue(item{kindQueue, keyOf(q)})
	}
	oldGrants := map[string]bool{}
	if old != nil {
		for _, e := range old.Status.Leases {
			oldGrants[e.UID] = true
		}
	}
	for _, e := range q.Status.Leases {
		if !oldGrants[e.UID] {
			c.enqueue(item{kindRun, types.NamespacedName{Namespace: q.Namespace, Name: e.Run}})
		}
	}
	// A spec-only edit can change holds even when the waiting order stays the same.
	if old == nil || !equality.Semantic.DeepEqual(old.Status.Holds, q.Status.Holds) {
		for _, name := range q.Status.Waiting {
			c.enqueue(item{kindRun, types.NamespacedName{Namespace: q.Namespace, Name: name}})
		}
	}
}
