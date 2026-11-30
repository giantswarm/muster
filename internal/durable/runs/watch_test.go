package runs

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// signallingCache is a fake cache whose informers say when a handler was
// added, so a test adds objects only once Run listens.
type signallingCache struct {
	*informertest.FakeInformers
	added chan struct{}
}

func (s signallingCache) GetInformer(ctx context.Context, obj ctrlclient.Object, opts ...ctrlcache.InformerGetOption) (ctrlcache.Informer, error) {
	inf, err := s.FakeInformers.GetInformer(ctx, obj, opts...)
	return signallingInformer{Informer: inf, added: s.added}, err
}

type signallingInformer struct {
	ctrlcache.Informer
	added chan struct{}
}

func (s signallingInformer) AddEventHandler(h toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	reg, err := s.Informer.AddEventHandler(h)
	s.added <- struct{}{}
	return reg, err
}

// waitFor fails the test unless ch delivers within a generous bound.
func waitFor[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func TestRunReconcilesWhatTheCacheDeliversUntilItsContextEnds(t *testing.T) {
	h := newHarness(t)
	called := make(chan string, 16)
	h.tools.called = called
	var probes, unregistered int
	var probe func() (bool, string)
	h.c.cfg.BusyProbe = func(name string, p func() (bool, string)) func() {
		probes++
		probe = p
		return func() { unregistered++ }
	}

	cache := signallingCache{FakeInformers: &informertest.FakeInformers{Scheme: testScheme()}, added: make(chan struct{}, 3)}
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.c.Run(ctx, cache) }()
	waitFor(t, cache.added, "the queue handler")
	waitFor(t, cache.added, "the run handler")
	waitFor(t, cache.added, "the procedure handler")
	waitFor(t, cache.added, "the trigger handler")
	assert.Equal(t, 1, probes)
	busy, _ := probe()
	assert.False(t, busy, "nothing is queued yet")

	proc := h.applyProcedure("a", 1, specA)
	h.createRun("watched", "a", "fixture/1")
	procs, err := cache.FakeInformerFor(ctx, &musterv1alpha1.Procedure{})
	require.NoError(t, err)
	runs, err := cache.FakeInformerFor(ctx, &musterv1alpha1.ProcedureRun{})
	require.NoError(t, err)
	procs.Add(proc)
	other := h.get("watched").DeepCopy()
	other.Namespace, other.Name = "org-a", "elsewhere"
	runs.Add(other)
	runs.Add(h.get("watched"))

	assert.Equal(t, "fixture.mark", waitFor(t, called, "the first call"))
	assert.Equal(t, "fixture.start", waitFor(t, called, "the second call"))
	assert.Equal(t, "fixture.check", waitFor(t, called, "the first poll"))

	cancel()
	require.NoError(t, waitFor(t, done, "Run to return"))
	assert.Equal(t, 1, unregistered, "the busy probe goes with the leadership")
	assert.False(t, h.clock.HasWaiters(), "the wakes stop with the leadership")
	assert.Empty(t, h.points("muster.procedure_runs"), "a follower reports no runs")
	assert.Equal(t, 1, h.tools.count("fixture.mark"), "the run in another namespace is not reconciled")
}

func TestRunEventsEnqueueTheRunAndItsProcedureWhenItsCountChanges(t *testing.T) {
	h := newHarness(t)
	q := h.c.queue.Load().q
	run := &musterv1alpha1.ProcedureRun{}
	run.Namespace, run.Name, run.Spec.Procedure = ns, "r", "p"
	queued := func() []item {
		var out []item
		for q.Len() > 0 {
			it, _ := q.Get()
			q.Done(it)
			out = append(out, it)
		}
		return out
	}

	h.c.runEvent(nil, run)
	assert.ElementsMatch(t, []item{{kindRun, key("r")}, {kindProcedure, key("p")}}, queued(), "a new run changes its Procedure's counts")
	h.c.runEvent(run, run.DeepCopy())
	assert.Equal(t, []item{{kindRun, key("r")}}, queued(), "a step that keeps its revision and end doesn't")
	ended := run.DeepCopy()
	ended.Status.Ended = true
	h.c.runEvent(run, ended)
	assert.ElementsMatch(t, []item{{kindRun, key("r")}, {kindProcedure, key("p")}}, queued())
	h.c.runEvent(nil, toolscache.DeletedFinalStateUnknown{Key: "muster/r", Obj: run})
	assert.ElementsMatch(t, []item{{kindRun, key("r")}, {kindProcedure, key("p")}}, queued(), "a deletion's tombstone")

	h.c.procedureEvent(&musterv1alpha1.Procedure{})
	assert.Empty(t, queued(), "a Procedure outside the namespace")
	h.c.runEvent(nil, "not an object")
	assert.Empty(t, queued())
}
