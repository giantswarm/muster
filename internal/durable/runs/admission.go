package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/durable/admission"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func (c *Controller) admissionStep(ctx context.Context, run *api.ProcedureRun, m *runMemory, rev *engine.Revision, a engine.Action) (bool, Requeue, error) {
	prev := run.Status.Admission
	if a.Kind == engine.Release || prev != nil && prev.Admitted {
		if prev != nil && prev.Queue != a.Queue {
			req, err := c.block(ctx, run, m, "QueueMismatch", fmt.Sprintf("step %s names Queue %s, run already uses %s", a.Step, a.Queue, prev.Queue))
			return false, req, err
		}
		return c.checkpoint(ctx, run, m, engine.ApplyAdmission(rev, engineRun(run), a, api.QueueLease{}, c.now()))
	}
	now := metav1.NewTime(c.now().UTC().Truncate(time.Second))
	st := run.Status.DeepCopy()
	req := &api.RunAdmission{Queue: a.Queue, QueueEntry: api.QueueEntry{Run: run.Name, UID: string(run.UID), Since: now}}
	if prev != nil && prev.Queue == a.Queue {
		req.Since = prev.Since
	}
	q := &api.Queue{}
	key := types.NamespacedName{Namespace: run.Namespace, Name: a.Queue}
	err := c.cfg.Client.Get(ctx, key, q)
	switch {
	case apierrors.IsNotFound(err):
		req.Hold = &api.QueueHold{Reason: fmt.Sprintf("queue %s does not exist", a.Queue), Since: now}
		if prev != nil && prev.Hold != nil && prev.Hold.Reason == req.Hold.Reason {
			req.Hold.Since = prev.Hold.Since
		}
	case err != nil:
		return false, RequeueNone, err
	default:
		for _, lease := range q.Status.Leases {
			if lease.UID == req.UID {
				return c.checkpoint(ctx, run, m, engine.ApplyAdmission(rev, engineRun(run), a, lease, c.now()))
			}
		}
		if h, ok := q.Status.Holds[req.UID]; ok {
			req.Hold = &h
		}
	}
	// The engine rendered the request from the run's own named readings,
	// polled like any other source of the run.
	class, fields, inputErr := a.AdmissionRequest()
	if inputErr != "" {
		req.InputError = inputErr
	} else {
		req.Class, req.Fields = class, encodeFields(fields)
	}
	req.Version = 1
	if prev != nil && prev.Queue == req.Queue {
		req.Version = prev.Version
		if req.Class != prev.Class || req.InputError != prev.InputError || !equality.Semantic.DeepEqual(req.Fields, prev.Fields) {
			req.Version++
		}
	}
	st.Admission = req
	return c.checkpoint(ctx, run, m, *st)
}

// reconcileQueue commits all grants and reservations with one resourceVersion
// precondition. Runs may advance only after reading their UID in that ledger.
func (c *Controller) reconcileQueue(ctx context.Context, key types.NamespacedName) error {
	defer c.cfg.Track(TrackQueue)()
	if !c.reconcilesNamespace(key.Namespace) {
		return nil
	}
	q := &api.Queue{}
	if err := c.cfg.Client.Get(ctx, key, q); err != nil {
		if apierrors.IsNotFound(err) {
			c.removeGateReader(item{kindQueue, key})
			c.metrics.forgetQueue(key)
			c.mu.Lock()
			delete(c.policies, key)
			c.mu.Unlock()
			return nil
		}
		return err
	}
	var runs api.ProcedureRunList
	if err := c.cfg.Client.List(ctx, &runs, ctrlclient.InNamespace(key.Namespace)); err != nil {
		return err
	}
	snap := queueSnapshot(q, runs.Items)
	snap.Now = c.now()
	policy, err := c.queuePolicy(q)
	var next api.QueueStatus
	if err != nil {
		c.removeGateReader(item{kindQueue, key})
		next = api.QueueStatus{Leases: snap.Leases, Reservations: snap.Reservations, Leased: len(snap.Leases)}
		for _, e := range snap.Queued {
			if next.Holds == nil {
				next.Holds = map[string]api.QueueHold{}
			}
			next.Holds[e.UID] = api.QueueHold{Reason: "invalid queue: " + err.Error(), Inputs: api.QueueInputs{Entry: e.Version}, Since: metav1.NewTime(snap.Now.UTC().Truncate(time.Second))}
			next.Waiting = append(next.Waiting, e.Run)
		}
		slices.Sort(next.Waiting)
		next.Held = len(next.Waiting)
	} else {
		snap.Readings = c.gateReadings(item{kindQueue, key}, policy.Sources(snap.Queued), queuedDryOnly(snap.Queued, runs.Items))
		next = policy.Admit(snap)
	}
	// Once the matching run has ended, even an active child lease cannot
	// recreate its reservation. That lease still counts in its own right.
	next.Reservations = liveReservations(next.Reservations, q.Spec, runs.Items)
	next.ObservedGeneration = q.Generation
	next.LedgerVersion = q.Status.LedgerVersion
	if !sameGrants(q.Status.Leases, next.Leases) || !equality.Semantic.DeepEqual(q.Status.Reservations, next.Reservations) {
		next.LedgerVersion++
	}
	// Only new grants get this batch's versions. Existing leases retain
	// exactly the evidence they were admitted with through later evaluations.
	for _, grant := range next.Leases[len(snap.Leases):] {
		grant.Inputs.Queue = q.Generation
		grant.Inputs.Ledger = next.LedgerVersion
	}
	for uid, h := range next.Holds {
		if old, ok := q.Status.Holds[uid]; ok && h.Limit == old.Limit && h.Gate == old.Gate && (h.Limit != "" || h.Gate != "" || old.Reason == h.Reason) {
			h.Since = old.Since
		}
		h.Inputs.Queue = q.Generation
		h.Inputs.Ledger = next.LedgerVersion
		next.Holds[uid] = h
	}
	c.metrics.evaluated(ctx, key)
	if !equality.Semantic.DeepEqual(q.Status, next) {
		if err := c.cfg.Fence.Check(); err != nil {
			return nil
		}
		q.Status = next
		if err := c.cfg.Client.Status().Update(ctx, q); err != nil {
			return err
		}
		c.metrics.admitted(ctx, key, next.Leased-len(snap.Leases))
	}
	c.metrics.observeQueue(key, next, snap.Queued)
	return nil
}

// Cache successful and invalid policies for one object generation. Queue
// reconciliation is serialized by key, while other queues can compile in parallel.
type compiledQueue struct {
	uid        types.UID
	generation int64
	policy     *admission.Policy
	err        error
}

func (c *Controller) queuePolicy(q *api.Queue) (*admission.Policy, error) {
	key := keyOf(q)
	c.mu.Lock()
	cached, ok := c.policies[key]
	c.mu.Unlock()
	if ok && cached.uid == q.UID && cached.generation == q.Generation {
		return cached.policy, cached.err
	}
	p, err := admission.Compile(q.Spec)
	c.mu.Lock()
	if c.policies == nil {
		c.policies = map[types.NamespacedName]compiledQueue{}
	}
	c.policies[key] = compiledQueue{uid: q.UID, generation: q.Generation, policy: p, err: err}
	c.mu.Unlock()
	return p, err
}

func queueSnapshot(q *api.Queue, runs []api.ProcedureRun) admission.Snapshot {
	s := admission.Snapshot{Reservations: liveReservations(q.Status.Reservations, q.Spec, runs)}
	active := map[string]*api.RunAdmission{}
	for _, r := range runs {
		a := r.Status.Admission
		if r.Namespace == q.Namespace && a != nil && a.Queue == q.Name && !r.Status.Ended && !a.Released && r.DeletionTimestamp.IsZero() {
			active[string(r.UID)] = a
		}
	}
	// Keep the committed grant, even if its run has not checkpointed it yet.
	// Its gate answers stay only until the run has them in its history.
	for _, e := range q.Status.Leases {
		if a, ok := active[e.UID]; ok {
			if a.Admitted {
				e.Readings = nil
			}
			s.Leases = append(s.Leases, e)
			delete(active, e.UID)
		}
	}
	for _, r := range runs {
		if a, ok := active[string(r.UID)]; ok {
			if a.Admitted {
				s.Leases = append(s.Leases, api.QueueLease{QueueEntry: a.QueueEntry, Inputs: a.Inputs})
			} else {
				s.Queued = append(s.Queued, a.QueueEntry)
			}
		}
	}
	return s
}

// sameGrants compares leases without their gate answers: dropping an answer
// the run has recorded leaves the ledger as it was.
func sameGrants(a, b []api.QueueLease) bool {
	return slices.EqualFunc(a, b, func(x, y api.QueueLease) bool {
		x.Readings, y.Readings = nil, nil
		return equality.Semantic.DeepEqual(x, y)
	})
}

func liveReservations(rs []api.QueueReservation, spec api.QueueSpec, runs []api.ProcedureRun) []api.QueueReservation {
	var live []api.QueueReservation
	for _, r := range rs {
		enabled := slices.ContainsFunc(spec.Limits, func(l api.QueueLimit) bool {
			return l.Name == r.Limit && l.ReserveUntilEnded == r.Procedure && l.Max != nil
		})
		if !enabled {
			continue
		}
		var ended, open bool
		for _, run := range runs {
			if run.Spec.Procedure == r.Procedure && run.Spec.Subject == r.Value {
				if r.OwnerUID != "" && r.OwnerUID != string(run.UID) {
					continue
				}
				if run.Status.Ended || !run.DeletionTimestamp.IsZero() {
					ended = true
				} else {
					open = true
					r.OwnerUID = string(run.UID)
					break
				}
			}
		}
		if open || !ended && r.OwnerUID == "" {
			live = append(live, r)
		}
	}
	return live
}

func encodeFields(fields map[string]any) *apiextensionsv1.JSON {
	if fields == nil {
		fields = map[string]any{}
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return &apiextensionsv1.JSON{Raw: raw}
}

func queuedDryOnly(queued []api.QueueEntry, runs []api.ProcedureRun) bool {
	if len(queued) == 0 {
		return false
	}
	modes := make(map[string]api.ProcedureMode, len(runs))
	for i := range runs {
		modes[string(runs[i].UID)] = runs[i].Status.Mode
	}
	for _, e := range queued {
		if modes[e.UID] != api.ProcedureModeDryRun {
			return false
		}
	}
	return true
}
