package runs

import (
	"context"
	"fmt"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// Run watches Procedures and ProcedureRuns through cache and reconciles them
// until ctx ends. It is the lead function of the leader elector: it starts
// when this replica leads and returns promptly once ctx ends.
//
// The caller owns cache: it starts it (before or after Run, Run doesn't
// mind) and it may outlive this replica's leadership. Run adds its event
// handlers to the cache's informers, which replay every object they hold, and
// removes them when it returns. It then stops its timers and forgets what it
// kept in memory, so the next term starts as a restarted process would.
func (c *Controller) Run(ctx context.Context, cache ctrlcache.Cache) error {
	q := newQueue()
	if previous := c.queue.Swap(&queueHolder{q: q}); previous != nil {
		previous.q.ShutDown()
	}
	unregister := c.cfg.BusyProbe("procedure-controller", func() (bool, string) {
		n := q.Len()
		return n > 0, fmt.Sprintf("%d durable-run reconciles queued", n)
	})
	defer func() {
		unregister()
		q.ShutDown()
		c.forgetAll()
		c.metrics.reset()
	}()

	runs, err := cache.GetInformer(ctx, &musterv1alpha1.ProcedureRun{})
	if err != nil {
		return fmt.Errorf("failed to watch procedure runs: %w", err)
	}
	procs, err := cache.GetInformer(ctx, &musterv1alpha1.Procedure{})
	if err != nil {
		return fmt.Errorf("failed to watch procedures: %w", err)
	}
	queues, err := cache.GetInformer(ctx, &musterv1alpha1.Queue{})
	if err != nil {
		return fmt.Errorf("failed to watch queues: %w", err)
	}
	queueReg, err := queues.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { c.queueEvent(nil, obj) }, UpdateFunc: c.queueEvent, DeleteFunc: func(obj any) { c.queueEvent(obj, nil) },
	})
	if err != nil {
		return fmt.Errorf("failed to watch queues: %w", err)
	}
	defer func() { _ = queues.RemoveEventHandler(queueReg) }()
	runReg, err := runs.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { c.runEvent(nil, obj) },
		UpdateFunc: c.runEvent,
		DeleteFunc: func(obj any) { c.runEvent(nil, obj) },
	})
	if err != nil {
		return fmt.Errorf("failed to watch procedure runs: %w", err)
	}
	defer func() { _ = runs.RemoveEventHandler(runReg) }()
	procReg, err := procs.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    c.procedureEvent,
		UpdateFunc: func(_, obj any) { c.procedureEvent(obj) },
		DeleteFunc: c.procedureEvent,
	})
	if err != nil {
		return fmt.Errorf("failed to watch procedures: %w", err)
	}
	defer func() { _ = procs.RemoveEventHandler(procReg) }()

	trigs, err := cache.GetInformer(ctx, &musterv1alpha1.Trigger{})
	if err != nil {
		return fmt.Errorf("failed to watch triggers: %w", err)
	}
	trigReg, err := trigs.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: c.triggerEvent,
		UpdateFunc: func(oldObj, obj any) {
			// A Trigger's own status writes don't wake it: its timer does.
			before, after := object(oldObj), object(obj)
			if before == nil || after == nil || before.GetGeneration() != after.GetGeneration() {
				c.triggerEvent(obj)
			}
		},
		DeleteFunc: c.triggerEvent,
	})
	if err != nil {
		return fmt.Errorf("failed to watch triggers: %w", err)
	}
	defer func() { _ = trigs.RemoveEventHandler(trigReg) }()

	logging.Info(logSubsystem, "reconciling durable runs (muster namespace %s)", c.cfg.Namespace)
	if err := c.sources.restore(ctx); err != nil {
		return fmt.Errorf("failed to list observations: %w", err)
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				if !c.processNext(ctx, q) {
					return
				}
			}
		})
	}
	<-ctx.Done()
	q.ShutDown()
	wg.Wait()
	logging.Info(logSubsystem, "stopped reconciling durable runs")
	return nil
}

// processNext reconciles the next item of q and reports false once q shut
// down.
func (c *Controller) processNext(ctx context.Context, q queue) bool {
	it, shutdown := q.Get()
	if shutdown {
		return false
	}
	defer q.Done(it)
	var (
		req Requeue
		err error
	)
	switch it.kind {
	case kindRun:
		req, err = c.ReconcileRun(ctx, it.key)
	case kindTrigger:
		err = c.reconcileTrigger(ctx, it)
	case kindQueue:
		err = c.reconcileQueue(ctx, it.key)
	case kindObservation:
		err = c.sources.reconcile(ctx, it.key)
	case kindGate:
		c.pollGate(ctx, it)
	case kindProcedure:
		err = c.ReconcileProcedure(ctx, it.key)
	}
	switch {
	case ctx.Err() != nil:
		q.Forget(it)
	case err != nil:
		logging.Warn(logSubsystem, "%s %s: %v", it.kind, it.key, err)
		q.AddRateLimited(it)
	case req == RequeueBackoff:
		q.AddRateLimited(it)
	case req == RequeueNow:
		q.Forget(it)
		q.Add(it)
	default:
		q.Forget(it)
	}
	return true
}

// object returns the object of an informer event, unwrapping a deletion's
// tombstone.
func object(obj any) metav1.Object {
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	o, _ := obj.(metav1.Object)
	return o
}

// runEvent enqueues the run, and its Procedure when the run's revision or
// end changed, so the Procedure's counts follow. Runs in namespaces without an
// organization principal are still enqueued so ReconcileRun can report
// Blocked (NoOrganizationPrincipal), without waking Procedures or Queues.
func (c *Controller) runEvent(oldObj, obj any) {
	o := object(obj)
	run, ok := o.(*musterv1alpha1.ProcedureRun)
	if !ok || run.Namespace == "" {
		return
	}
	c.enqueue(item{kind: kindRun, key: keyOf(run)})
	if !c.reconcilesNamespace(run.Namespace) {
		return
	}
	if owner := metav1.GetControllerOf(run); owner != nil && owner.Kind == musterv1alpha1.KindProcedureRun && owner.APIVersion == musterv1alpha1.GroupVersion.String() {
		c.enqueue(item{kind: kindRun, key: types.NamespacedName{Namespace: run.Namespace, Name: owner.Name}})
	}
	old, _ := object(oldObj).(*musterv1alpha1.ProcedureRun)
	c.admissionEvent(old, run)
	if old != nil && old.Status.Ended == run.Status.Ended && generationOf(old) == generationOf(run) {
		return
	}
	c.enqueue(item{kind: kindProcedure, key: types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.Procedure}})
}

func generationOf(run *musterv1alpha1.ProcedureRun) int64 {
	if run.Status.Revision == nil {
		return 0
	}
	return run.Status.Revision.Generation
}

func (c *Controller) procedureEvent(obj any) {
	c.objectEvent(kindProcedure, obj)
}

func (c *Controller) triggerEvent(obj any) {
	c.objectEvent(kindTrigger, obj)
}

// objectEvent enqueues an object of a reconciled namespace as kind.
func (c *Controller) objectEvent(kind itemKind, obj any) {
	o := object(obj)
	if o == nil || !c.reconcilesNamespace(o.GetNamespace()) {
		return
	}
	c.enqueue(item{kind: kind, key: keyOf(o)})
}
