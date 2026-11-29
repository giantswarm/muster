package runs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestOrganizationPrincipalUnavailableRetriesOnRealClock(t *testing.T) {
	h := newHarness(t)
	p := orgPrincipal("org-a")
	h.tools.setPrincipal(p)
	h.tools.serveIn("org-a", "notes.add", false, text(`{"added":true}`))
	h.applyProcedureIn("org-a", "p", 1, `
mode: live
start: CALLING
states:
  CALLING:
    steps: [{id: add, call: notes.add, args: {text: "${ subject }"}}]
    transitions: [{end: done}]
`)

	h.tools.actAsHook = func(ctx context.Context, _ string, _ int) (context.Context, api.OrganizationPrincipal, error) {
		return nil, api.OrganizationPrincipal{}, fmt.Errorf("act as org-a: %w: 503", api.ErrOrganizationPrincipalUnavailable)
	}
	h.createRunIn("org-a", "r-down", "p", "s1")
	assert.Equal(t, RequeueBackoff, h.reconcileIn("org-a", "r-down"))
	run := h.getIn("org-a", "r-down")
	assert.Empty(t, run.Status.Refusals)
	assert.False(t, run.Status.Ended)
	assert.Equal(t, 5, h.tools.actAsCount("org-a"), "transient Dex failure retries DefaultTries times")

	h.tools.actAsHook = func(ctx context.Context, _ string, n int) (context.Context, api.OrganizationPrincipal, error) {
		if n <= 6 {
			return nil, api.OrganizationPrincipal{}, fmt.Errorf("act as org-a: %w", api.ErrOrganizationPrincipalUnavailable)
		}
		return api.WithOrganizationPrincipal(ctx, p), p, nil
	}
	assert.Equal(t, RequeueNone, h.reconcileIn("org-a", "r-down"))
	run = h.getIn("org-a", "r-down")
	assert.True(t, run.Status.Ended)
	assert.Equal(t, "done", run.Status.Outcome)
	calls := h.tools.requestsIn("org-a", "notes.add")
	require.Len(t, calls, 1)
	assert.Equal(t, "client:org-a-principal", calls[0].as)
}

func TestNamespaceWithoutPrincipalIsBlockedAndNotReconciled(t *testing.T) {
	h := newHarness(t)
	h.tools.serveIn("org-c", "notes.add", false, text(`{"added":true}`))

	proc := &v1.Procedure{ObjectMeta: metav1.ObjectMeta{Namespace: "org-c", Name: "p", UID: "uid-org-c-p", Generation: 1}}
	require.NoError(t, yaml.Unmarshal([]byte("mode: live\nstart: A\nstates:\n  A:\n    steps: [{call: notes.add}]\n    transitions: [{end: done}]\n"), &proc.Spec))
	require.NoError(t, h.client.Create(h.ctx, proc))
	require.NoError(t, h.c.ReconcileProcedure(h.ctx, types.NamespacedName{Namespace: "org-c", Name: "p"}))
	require.NoError(t, h.client.Get(h.ctx, types.NamespacedName{Namespace: "org-c", Name: "p"}, proc))
	assert.Zero(t, proc.Status.CurrentRevision)

	q := &v1.Queue{ObjectMeta: metav1.ObjectMeta{Namespace: "org-c", Name: "q"}}
	require.NoError(t, h.client.Create(h.ctx, q))
	require.NoError(t, h.c.reconcileQueue(h.ctx, types.NamespacedName{Namespace: "org-c", Name: "q"}))
	require.NoError(t, h.c.reconcileTrigger(h.ctx, item{kind: kindTrigger, key: types.NamespacedName{Namespace: "org-c", Name: "t"}}))

	h.createRunIn("org-c", "r1", "p", "s1")
	assert.Equal(t, RequeueNone, h.reconcileIn("org-c", "r1"))
	run := h.getIn("org-c", "r1")
	assert.Empty(t, run.Finalizers)
	assert.Nil(t, run.Status.Revision)
	blocked := condition(run.Status.Conditions, ConditionBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, metav1.ConditionTrue, blocked.Status)
	assert.Equal(t, ReasonNoPrincipal, blocked.Reason)
	assert.Contains(t, blocked.Message, "org-c")
	assert.Empty(t, h.tools.callsIn("org-c"))

	rv := run.ResourceVersion
	assert.Equal(t, RequeueNone, h.reconcileIn("org-c", "r1"))
	assert.Equal(t, rv, h.getIn("org-c", "r1").ResourceVersion)

	del := h.createRunIn("org-c", "r-del", "p", "s2")
	del.Finalizers = []string{Finalizer}
	require.NoError(t, h.client.Update(h.ctx, del))
	require.NoError(t, h.client.Delete(h.ctx, del))
	assert.Equal(t, RequeueNone, h.reconcileIn("org-c", "r-del"))

	h.tools.setPrincipal(orgPrincipal("org-c"))
	require.NoError(t, h.c.ReconcileProcedure(h.ctx, types.NamespacedName{Namespace: "org-c", Name: "p"}))
	assert.Equal(t, RequeueNone, h.reconcileIn("org-c", "r1"))
	run = h.getIn("org-c", "r1")
	assert.True(t, run.Status.Ended)
	assert.Equal(t, "done", run.Status.Outcome)
	assert.Nil(t, condition(run.Status.Conditions, ConditionBlocked))
	assert.Len(t, h.tools.requestsIn("org-c", "notes.add"), 1)
}

func TestQueueGatesAndWatchIsolatedAcrossOrganizations(t *testing.T) {
	h := newHarness(t)
	h.tools.setPrincipal(orgPrincipal("org-a"))
	h.tools.setPrincipal(orgPrincipal("org-b"))
	h.tools.serveIn("org-a", "ci.status", true, text(`{"open":true}`))
	h.tools.serveIn("org-b", "ci.status", true, text(`{"open":false}`))

	const gatedProc = `
mode: live
start: WAIT
states:
  WAIT:
    steps:
      - {admit: starts, class: standard}
      - {release: starts}
    transitions: [{end: done}]
`
	for _, org := range []string{"org-a", "org-b"} {
		h.applyProcedureIn(org, "gated", 1, gatedProc)
		q := &v1.Queue{
			ObjectMeta: metav1.ObjectMeta{Namespace: org, Name: "starts"},
			Spec: v1.QueueSpec{
				Limits: []v1.QueueLimit{{Name: "cap", Key: "entry.class", Max: ptr.To(1)}},
				Gates:  []v1.QueueGate{{Name: "ci", Tool: "ci.status", MaxAge: "5m", Pass: "result.open == true", Reason: "'ci closed'"}},
			},
		}
		require.NoError(t, h.client.Create(h.ctx, q))
		h.createRunIn(org, "r1", "gated", "s1")
		h.reconcileIn(org, "r1")
		require.NoError(t, h.c.reconcileQueue(h.ctx, types.NamespacedName{Namespace: org, Name: "starts"}))
	}
	wq := h.c.queue.Load().q
	for wq.Len() > 0 {
		it, _ := wq.Get()
		wq.Done(it)
		switch it.kind {
		case kindGate:
			h.c.pollGate(h.ctx, it)
		case kindQueue:
			require.NoError(t, h.c.reconcileQueue(h.ctx, it.key))
		}
	}
	for _, org := range []string{"org-a", "org-b"} {
		require.NoError(t, h.c.reconcileQueue(h.ctx, types.NamespacedName{Namespace: org, Name: "starts"}))
	}
	var qA, qB v1.Queue
	require.NoError(t, h.client.Get(h.ctx, types.NamespacedName{Namespace: "org-a", Name: "starts"}, &qA))
	require.NoError(t, h.client.Get(h.ctx, types.NamespacedName{Namespace: "org-b", Name: "starts"}, &qB))
	assert.Equal(t, 1, qA.Status.Leased, "org-a gate is open")
	assert.Equal(t, 0, qB.Status.Leased, "org-b gate is closed; org-a's cached reading did not leak")
	assert.Equal(t, "client:org-a-principal", h.tools.requestsIn("org-a", "ci.status")[0].as)
	assert.Equal(t, "client:org-b-principal", h.tools.requestsIn("org-b", "ci.status")[0].as)

	called := make(chan string, 16)
	h.tools.called = called
	h.tools.serveIn("org-a", "notes.add", false, text(`{"added":true}`))
	h.applyProcedureIn("org-a", "watched-org", 1, "mode: live\nstart: A\nstates:\n  A:\n    steps: [{call: notes.add}]\n    transitions: [{end: done}]\n")
	runA := h.createRunIn("org-a", "w-a", "watched-org", "s1")
	runC := h.createRunIn("org-c", "w-c", "watched-org", "s1")

	cache := signallingCache{FakeInformers: &informertest.FakeInformers{Scheme: testScheme()}, added: make(chan struct{}, 4)}
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.c.Run(ctx, cache) }()
	for range 4 {
		waitFor(t, cache.added, "informer handler")
	}
	runsInf, err := cache.FakeInformerFor(ctx, &v1.ProcedureRun{})
	require.NoError(t, err)
	runsInf.Add(runA)
	runsInf.Add(runC)
	assert.Equal(t, "notes.add", waitFor(t, called, "org-a call"))
	require.Eventually(t, func() bool {
		return condition(h.getIn("org-c", "w-c").Status.Conditions, ConditionBlocked) != nil
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, waitFor(t, done, "Run to return"))

	// Use a fresh controller with a live workqueue after Run shut its queue down.
	h.restart()
	h.tools.setPrincipal(orgPrincipal("org-a"))
	h.tools.setPrincipal(orgPrincipal("org-b"))
	tc1, err := h.c.triggerController("org-a")
	require.NoError(t, err)
	tc2, err := h.c.triggerController("org-a")
	require.NoError(t, err)
	assert.Same(t, tc1, tc2)
	tcMuster, err := h.c.triggerController(ns)
	require.NoError(t, err)
	assert.Same(t, h.c.triggers, tcMuster)

	qKeyA := types.NamespacedName{Namespace: "org-a", Name: "starts"}
	qKeyB := types.NamespacedName{Namespace: "org-b", Name: "starts"}
	qObjC := &v1.Queue{ObjectMeta: metav1.ObjectMeta{Namespace: "org-c", Name: "starts"}}
	h.c.queueEvent(nil, qObjC)
	assert.Zero(t, h.c.queue.Load().q.Len(), "queueEvent ignores unconfigured namespaces")

	qAWithRes := &v1.Queue{
		ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "starts", ResourceVersion: "1"},
		Status:     v1.QueueStatus{Reservations: []v1.QueueReservation{{Limit: "l", Procedure: "p", Value: "s1"}}},
	}
	qBWithRes := &v1.Queue{
		ObjectMeta: metav1.ObjectMeta{Namespace: "org-b", Name: "starts", ResourceVersion: "1"},
		Status:     v1.QueueStatus{Reservations: []v1.QueueReservation{{Limit: "l", Procedure: "p", Value: "s1"}}},
	}
	h.c.queueEvent(nil, qAWithRes)
	h.c.queueEvent(nil, qBWithRes)
	for h.c.queue.Load().q.Len() > 0 {
		it, _ := h.c.queue.Load().q.Get()
		h.c.queue.Load().q.Done(it)
	}
	endedA := &v1.ProcedureRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "r-end"},
		Spec:       v1.ProcedureRunSpec{Procedure: "p", Subject: "s1"},
		Status:     v1.ProcedureRunStatus{Ended: true},
	}
	h.c.admissionEvent(nil, endedA)
	var woken []item
	for h.c.queue.Load().q.Len() > 0 {
		it, _ := h.c.queue.Load().q.Get()
		h.c.queue.Load().q.Done(it)
		woken = append(woken, it)
	}
	assert.Equal(t, []item{{kind: kindQueue, key: qKeyA}}, woken, "org-a run end must not wake org-b's queue reservation")
	assert.NotEqual(t, qKeyA, qKeyB)
}

func TestAHeldCallNamesThePrincipalItWouldCallAs(t *testing.T) {
	h := newHarness(t)
	h.tools.setPrincipal(orgPrincipal("org-a"))
	h.tools.serveIn("org-a", "notes.add", false, text(`{"added":true}`))
	h.applyProcedureIn("org-a", "p", 1, `
start: ADDING
states:
  ADDING:
    steps: [{id: add, call: notes.add, args: {text: "${ subject }"}}]
    transitions: [{end: done}]
`)
	h.createRunIn("org-a", "r1", "p", "s1")
	h.reconcileIn("org-a", "r1")
	run := h.getIn("org-a", "r1")
	require.True(t, run.Status.Ended)
	assert.Equal(t, "dryRun", run.Status.Outcome)
	assert.Empty(t, h.tools.requestsIn("org-a", "notes.add"), "a dry run makes no write")
	entries, err := h.memory.List(h.ctx, string(run.UID))
	require.NoError(t, err)
	var held []history.Entry
	for _, e := range entries {
		if e.Kind == history.KindHeld {
			held = append(held, e)
		}
	}
	require.Len(t, held, 1)
	assert.Equal(t, "client:org-a-principal", held[0].Principal, "the row says whom the call would have been made as")
}
