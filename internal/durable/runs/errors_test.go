package runs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

var errAway = errors.New("the API server is away")

func conflict() error {
	return apierrors.NewConflict(schema.GroupResource{Group: "muster.giantswarm.io", Resource: "procedureruns"}, "x", errors.New("changed"))
}

func updateStatus(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
	return c.SubResource(sub).Update(ctx, obj, opts...)
}

func TestAStaleReadMakesNoCall(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.createRun("stale", "a", "fixture/1")
	before := h.get("stale")
	h.reconcile("stale")
	calls := h.tools.total()

	h.intercept(interceptor.Funcs{Get: func(ctx context.Context, c ctrlclient.WithWatch, k ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
		if run, ok := obj.(*musterv1alpha1.ProcedureRun); ok {
			before.DeepCopyInto(run)
			return nil
		}
		return c.Get(ctx, k, obj, opts...)
	}})
	assert.Equal(t, RequeueBackoff, h.reconcile("stale"), "a read older than this process's last write waits for the newer one")
	assert.Equal(t, calls, h.tools.total())
}

func TestAConflictingWriteIsRetriedAtOnceWithTheSameKey(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.createRun("conflict", "a", "fixture/1")
	finalizerConflicts, statusConflicts := 0, 0
	h.intercept(interceptor.Funcs{
		Update: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.UpdateOption) error {
			if finalizerConflicts == 0 {
				finalizerConflicts++
				return conflict()
			}
			return c.Update(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
			if run, ok := obj.(*musterv1alpha1.ProcedureRun); ok && run.Status.Step == 1 && statusConflicts == 0 {
				statusConflicts++
				return conflict()
			}
			return updateStatus(ctx, c, sub, obj, opts...)
		},
	})
	req, err := h.c.ReconcileRun(h.ctx, key("conflict"))
	require.NoError(t, err)
	assert.Equal(t, RequeueNow, req, "a conflicting finalizer")
	assert.Equal(t, RequeueNone, h.reconcile("conflict"))
	marks := h.tools.requests("fixture.mark")
	require.Len(t, marks, 2, "the call whose answer wasn't written is made again")
	assert.Equal(t, marks[0].key, marks[1].key)
	assert.Equal(t, "WAITING", h.get("conflict").Status.State)
	assert.Equal(t, float64(1), h.points("muster.procedure_reconcile_errors")["run/conflict"])
}

func TestAPIServerErrorsAreReturned(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.createRun("err", "a", "fixture/1")

	h.intercept(interceptor.Funcs{Get: func(context.Context, ctrlclient.WithWatch, ctrlclient.ObjectKey, ctrlclient.Object, ...ctrlclient.GetOption) error {
		return errAway
	}})
	_, err := h.c.ReconcileRun(h.ctx, key("err"))
	assert.ErrorIs(t, err, errAway)
	assert.ErrorIs(t, h.c.ReconcileProcedure(h.ctx, key("a")), errAway)

	h.intercept(interceptor.Funcs{Update: func(context.Context, ctrlclient.WithWatch, ctrlclient.Object, ...ctrlclient.UpdateOption) error {
		return errAway
	}})
	_, err = h.c.ReconcileRun(h.ctx, key("err"))
	assert.ErrorIs(t, err, errAway, "the finalizer")

	h.intercept(interceptor.Funcs{SubResourceUpdate: func(context.Context, ctrlclient.Client, string, ctrlclient.Object, ...ctrlclient.SubResourceUpdateOption) error {
		return errAway
	}})
	_, err = h.c.ReconcileRun(h.ctx, key("err"))
	assert.ErrorIs(t, err, errAway, "the status")
	require.NoError(t, h.client.Update(h.ctx, h.procedureWithGeneration("a", 2)))
	assert.ErrorIs(t, h.c.ReconcileProcedure(h.ctx, key("a")), errAway)

	h.intercept(interceptor.Funcs{List: func(context.Context, ctrlclient.WithWatch, ctrlclient.ObjectList, ...ctrlclient.ListOption) error {
		return errAway
	}})
	assert.ErrorIs(t, h.c.ReconcileProcedure(h.ctx, key("a")), errAway)

	h.intercept(interceptor.Funcs{})
	h.c.cfg.Revisions = failingRevisions{}
	h.c.revs.reset()
	assert.ErrorIs(t, h.c.ReconcileProcedure(h.ctx, key("a")), errAway, "storing the revision")
	assert.Equal(t, RequeueBackoff, h.reconcile("err"), "loading the revision")

	h.c.cfg.Revisions = HistoryRevisions{Store: h.memory}
	h.reconcile("err")
	require.NoError(t, h.client.Delete(h.ctx, h.get("err")))
	h.intercept(interceptor.Funcs{Update: func(context.Context, ctrlclient.WithWatch, ctrlclient.Object, ...ctrlclient.UpdateOption) error {
		return errAway
	}})
	_, err = h.c.ReconcileRun(h.ctx, key("err"))
	assert.ErrorIs(t, err, errAway, "removing the finalizer")
}

// procedureWithGeneration returns the Procedure at a new generation.
func (h *harness) procedureWithGeneration(name string, generation int64) *musterv1alpha1.Procedure {
	proc := h.procedure(name)
	proc.Generation = generation
	proc.Spec.Description = "changed"
	return proc
}

type failingRevisions struct{}

func (failingRevisions) Put(context.Context, StoredRevision) error { return errAway }
func (failingRevisions) Get(context.Context, string, int64) (StoredRevision, bool, error) {
	return StoredRevision{}, false, errAway
}

func TestARevisionThatNoLongerCompilesBlocksTheRun(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	require.NoError(t, h.memory.PutRevision(h.ctx, history.Revision{
		ProcedureUID: "uid-a", Generation: 7, Namespace: ns, Procedure: "a", At: t0,
		Spec: json.RawMessage(`{"start":"NOPE","states":{"A":{}}}`),
	}))
	proc := h.procedure("a")
	proc.Status.CurrentRevision = 7
	require.NoError(t, h.client.Status().Update(h.ctx, proc))
	h.createRun("invalid", "a", "fixture/1")
	h.reconcile("invalid")
	blocked := condition(h.get("invalid").Status.Conditions, ConditionBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, ReasonRevisionInvalid, blocked.Reason)
	assert.Contains(t, blocked.Message, "no longer compiles")
}

func TestWorkersRequeueAsReconcilesAsk(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.createRun("conflict", "a", "fixture/1")
	conflicted := false
	h.intercept(interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, k ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if k.Name == "broken" || k.Name == "broken-too" {
				return errAway
			}
			return c.Get(ctx, k, obj, opts...)
		},
		Update: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.UpdateOption) error {
			if !conflicted {
				conflicted = true
				return conflict()
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	// Backoffs of an hour keep what backs off out of the queue for the test.
	q := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.NewTypedItemExponentialFailureRateLimiter[item](time.Hour, time.Hour),
		workqueue.TypedRateLimitingQueueConfig[item]{},
	)
	process := func(it item) {
		q.Add(it)
		assert.True(t, h.c.processNext(h.ctx, q))
	}

	broken := item{kind: kindRun, key: key("broken")}
	process(broken)
	assert.Equal(t, 1, q.NumRequeues(broken), "an error backs off")
	brokenProcedure := item{kind: kindProcedure, key: key("broken")}
	process(brokenProcedure)
	assert.Equal(t, 1, q.NumRequeues(brokenProcedure))

	again := item{kind: kindRun, key: key("conflict")}
	process(again)
	assert.Equal(t, 1, q.Len(), "a conflict is retried at once")
	assert.True(t, h.c.processNext(h.ctx, q))
	assert.Zero(t, q.NumRequeues(again))

	h.history.fail(true)
	h.createRun("unwritten", "a", "fixture/2")
	unwritten := item{kind: kindRun, key: key("unwritten")}
	process(unwritten)
	assert.Equal(t, 1, q.NumRequeues(unwritten), "an unwritten row backs off")

	canceled, cancel := context.WithCancel(h.ctx)
	cancel()
	cut := item{kind: kindRun, key: key("broken-too")}
	q.Add(cut)
	assert.True(t, h.c.processNext(canceled, q))
	assert.Zero(t, q.NumRequeues(cut), "work cut short by the end of the leadership is forgotten")

	q.ShutDown()
	assert.False(t, h.c.processNext(h.ctx, q))
}

func TestAToolNotServedBlocksTheRunUntilItIs(t *testing.T) {
	for _, tc := range []struct{ spec, tool, says string }{
		{specA, "fixture.mark", "tool fixture.mark of step #1 is not served"},
		{specC, "fixture.check", "tool fixture.check of wait check is not served"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			h := newHarness(t)
			h.applyProcedure("a", 1, tc.spec)
			h.tools.mu.Lock()
			readOnly := h.tools.readOnly[tc.tool]
			delete(h.tools.readOnly, tc.tool)
			h.tools.mu.Unlock()
			h.createRun("missing", "a", "fixture/1")

			h.reconcile("missing")
			blocked := condition(h.get("missing").Status.Conditions, ConditionBlocked)
			require.NotNil(t, blocked, "the run's status says why it doesn't move")
			assert.Equal(t, ReasonToolNotServed, blocked.Reason)
			assert.Contains(t, blocked.Message, tc.says)
			assert.Zero(t, h.tools.total())
			h.clock.Step(DefaultPollInterval)
			h.reconcile("missing")
			assert.Equal(t, ReasonToolNotServed, condition(h.get("missing").Status.Conditions, ConditionBlocked).Reason,
				"still not served: no refusal, another try")

			h.tools.mu.Lock()
			h.tools.readOnly[tc.tool] = readOnly
			h.tools.mu.Unlock()
			h.clock.Step(DefaultPollInterval)
			h.reconcile("missing")
			assert.Nil(t, condition(h.get("missing").Status.Conditions, ConditionBlocked), "served again: the condition goes")
			assert.Equal(t, 1, h.tools.count(tc.tool))
		})
	}
}

func TestASourceNotServedSaysSoUntilItIs(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, `
mode: live
start: WAITING
escalate: ESCALATED
observe:
  check:
    tool: fixture.check
    args: { subject: "${ subject }" }
states:
  WAITING:
    steps:
      - id: ready
        waitUntil: "check.status == 'done'"
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    transitions:
      - end: escalated
`)
	h.tools.mu.Lock()
	readOnly := h.tools.readOnly["fixture.check"]
	delete(h.tools.readOnly, "fixture.check")
	h.tools.mu.Unlock()
	h.createRun("missing", "a", "fixture/1")

	h.reconcile("missing")
	got := condition(h.get("missing").Status.Conditions, ConditionSourceNotServed)
	require.NotNil(t, got, "the run's status says why its source is not read")
	assert.Equal(t, ReasonToolNotServed, got.Reason)
	assert.Contains(t, got.Message, "tool fixture.check of source check is not served")
	assert.Nil(t, condition(h.get("missing").Status.Conditions, ConditionBlocked), "a source not served holds no step")
	assert.Zero(t, h.tools.total())
	h.clock.Step(DefaultPollInterval)
	h.reconcile("missing")
	assert.NotNil(t, condition(h.get("missing").Status.Conditions, ConditionSourceNotServed), "still not served")

	h.tools.mu.Lock()
	h.tools.readOnly["fixture.check"] = readOnly
	h.tools.mu.Unlock()
	h.clock.Step(DefaultPollInterval)
	h.reconcile("missing")
	assert.Nil(t, condition(h.get("missing").Status.Conditions, ConditionSourceNotServed), "served again: the condition goes")
	assert.Equal(t, 1, h.tools.count("fixture.check"))
}
