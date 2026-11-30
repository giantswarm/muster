package runs

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/muster/v5/internal/durable/admission"
	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

const queueProcedure = `
mode: live
start: QUEUED
escalate: BLOCKED
states:
  QUEUED:
    steps:
      - admit: starts
        class: starting
        fields: {owner: alice}
      - call: fixture.mark
    transitions: [{to: WORKING}]
  WORKING:
    steps:
      - id: work
        waitUntil: work.status == 'done'
        observe: fixture.check
        deadline: 7d
        atDeadline: escalate
      - release: starts
    transitions: [{end: done}]
  BLOCKED:
    transitions: [{end: blocked}]
`

func (h *harness) createQueue(maximum int) *api.Queue {
	q := &api.Queue{ObjectMeta: metav1.ObjectMeta{Name: "starts", Namespace: ns, Generation: 1},
		Spec: api.QueueSpec{Limits: []api.QueueLimit{{Name: "items per person", Key: "entry.fields.owner", Max: ptr.To(maximum)}}}}
	require.NoError(h.t, h.client.Create(h.ctx, q))
	return q
}
func (h *harness) ledger() *api.Queue {
	q := &api.Queue{}
	require.NoError(h.t, h.client.Get(h.ctx, key("starts"), q))
	return q
}

func TestAdmissionRecoversCommittedLeaseAndWakesOnRelease(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("work", 1, queueProcedure)
	h.createQueue(1)
	for _, name := range []string{"a", "b"} {
		h.createRun(name, "work", name)
		h.reconcile(name)
	}
	reconcile := func() { require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts"))) }
	reconcile()
	require.Equal(t, 1, h.ledger().Status.Leased)
	require.Equal(t, 0, h.tools.count("fixture.mark"), "ledger commits before any admitted work")
	require.Equal(t, map[string]float64{"muster/starts": 1}, h.points("muster.queue_admissions"))
	h.restart()
	reconcile()
	h.reconcile("a")
	h.reconcile("b")
	require.Equal(t, "WORKING", h.get("a").Status.State)
	require.Equal(t, &api.QueueInputs{Entry: 1, Queue: 1, Ledger: h.ledger().Status.LedgerVersion}, h.get("a").Status.Admission.Inputs)
	held := h.get("b")
	require.Equal(t, "limit items per person owner=alice 1/1", held.Status.Admission.Hold.Reason)
	require.Equal(t, h.ledger().Status.LedgerVersion, held.Status.Admission.Hold.Inputs.Ledger)
	require.Equal(t, int64(1), held.Status.Admission.Hold.Inputs.Queue)
	// Replaying the run and queue does not write either object.
	before := h.ledger().ResourceVersion
	h.clock.Step(5 * time.Hour)
	h.reconcile("b")
	reconcile()
	require.Equal(t, before, h.ledger().ResourceVersion)
	require.Equal(t, held.ResourceVersion, h.get("b").ResourceVersion)
	h.tools.answer("fixture.check", text(`{"status":"done"}`))
	h.reconcile("a")
	require.True(t, h.get("a").Status.Admission.Released)
	require.True(t, h.get("a").Status.Ended)
	reconcile()
	h.reconcile("b")
	reconcile()
	require.Equal(t, 2, h.tools.count("fixture.mark"))
	require.Empty(t, h.ledger().Status.Waiting)
	require.Empty(t, h.ledger().Status.Leases)
	for _, name := range []string{"a", "b"} {
		rows, err := h.memory.List(h.ctx, "uid-"+name)
		require.NoError(t, err)
		n := 0
		for _, r := range rows {
			if r.Step == "admission" && r.Outcome == "admitted" {
				n++
			}
		}
		require.Equal(t, 1, n)
	}
}

func TestAdmissionFenceMissingQueueAndGeneration(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("work", 1, queueProcedure)
	h.createRun("r", "work", "one")
	h.reconcile("r")
	require.Equal(t, "queue starts does not exist", h.get("r").Status.Admission.Hold.Reason)
	h.createQueue(0)
	h.fence.set(errors.New("lost lease"))
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	require.Empty(t, h.ledger().Status.Holds)
	h.fence.set(nil)
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("r")
	held := h.get("r").Status.Admission.Hold
	require.Equal(t, "limit items per person owner=alice 0/0", held.Reason)
	q := h.ledger()
	q.Generation = 2
	require.NoError(t, h.client.Update(h.ctx, q))
	h.clock.Step(time.Minute)
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("r")
	held2 := h.get("r").Status.Admission.Hold
	require.Equal(t, held.Since, held2.Since)
	require.Equal(t, int64(2), held2.Inputs.Queue)
	require.Equal(t, int64(2), h.ledger().Status.ObservedGeneration)
	q = h.ledger()
	q.Generation++
	q.Spec.Limits[0].Max = ptr.To(1)
	require.NoError(t, h.client.Update(h.ctx, q))
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("r")
	require.True(t, h.get("r").Status.Admission.Admitted)
}

func TestAdmissionSourcesChangeWaitingOrderAndOwner(t *testing.T) {
	h := newHarness(t)
	const spec = `
mode: live
start: QUEUED
observe:
  item: {tool: fixture.check, args: {subject: "${ subject }"}}
let:
  owner: "${ item.assignee != '' ? item.assignee : (item.parent != null && item.parent.assignee != '' ? item.parent.assignee : triageOwner) }"
  triageOwner: bob
states:
  QUEUED:
    steps:
      - admit: starts
        class: starting
        fields: {owner: "${ owner }", priority: "${ item.priority }"}
    transitions: [{to: WORKING}]
  WORKING:
    steps:
      - id: done
        waitUntil: item.status == 'done'
        deadline: 7d
        atDeadline: QUEUED
    transitions: [{end: done}]
`
	h.applyProcedure("ranked", 1, spec)
	q := h.createQueue(0)
	q.Spec.Order = []string{"entry.fields.priority"}
	require.NoError(t, h.client.Update(h.ctx, q))
	for _, tc := range []struct {
		name, assignee, parent, owner string
		rank                          int
	}{
		{"a", "alice", `{"assignee":"dave"}`, "alice", 3}, {"b", "", `{"assignee":"dave"}`, "dave", 1}, {"c", "", "null", "bob", 2}, {"d", "", `{"assignee":""}`, "bob", 4},
	} {
		// The run reads its own named source; the admit step renders from it.
		h.tools.answer("fixture.check", text(fmt.Sprintf(`{"status":"open","assignee":%q,"parent":%s,"priority":%d}`, tc.assignee, tc.parent, tc.rank)))
		h.createRun(tc.name, "ranked", tc.name)
		h.reconcile(tc.name)
		h.reconcile(tc.name)
		var f map[string]any
		require.NoError(t, json.Unmarshal(h.get(tc.name).Status.Admission.Fields.Raw, &f))
		require.Equal(t, tc.owner, f["owner"])
	}
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	require.Equal(t, []string{"b", "c", "a", "d"}, h.ledger().Status.Waiting)
	h.reconcile("a")
	since := h.get("a").Status.Admission.Since
	h.clock.Step(DefaultPollInterval)
	h.tools.answer("fixture.check", text(`{"status":"open","assignee":"alice","priority":0}`))
	h.reconcile("a")
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	require.Equal(t, []string{"a", "b", "c", "d"}, h.ledger().Status.Waiting)
	require.Equal(t, since, h.get("a").Status.Admission.Since)
	q = h.ledger()
	q.Generation++
	q.Spec.Limits[0].Max = ptr.To(1)
	require.NoError(t, h.client.Update(h.ctx, q))
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("a")
	require.Equal(t, "WORKING", h.get("a").Status.State)
	require.Equal(t, &api.QueueInputs{Entry: 2, Queue: 2, Ledger: h.ledger().Status.LedgerVersion}, h.get("a").Status.Admission.Inputs)
}

func TestGateSharesReadsAndPreservesLastSuccessfulTime(t *testing.T) {
	h := newHarness(t)
	src := admission.Source{Tool: "fixture.check", Arguments: "{}"}
	q1, q2 := item{kindQueue, key("one")}, item{kindQueue, key("two")}
	want := map[admission.Source]bool{src: true}
	require.Empty(t, h.c.gateReadings(q1, want, false))
	require.Empty(t, h.c.gateReadings(q2, want, false))
	h.c.pollGate(h.ctx, sourceItem(ns, src))
	for _, k := range []item{q1, q2} {
		r := h.c.gateReadings(k, want, false)[src]
		require.Equal(t, t0, r.At)
		require.Empty(t, r.Principal)
	}
	require.Equal(t, 1, h.tools.count("fixture.check"))
	h.clock.Step(time.Minute)
	h.tools.answer("fixture.check", func(int, map[string]any) (*mcp.CallToolResult, error) { return nil, errors.New("source down") })
	h.c.pollGate(h.ctx, sourceItem(ns, src))
	require.Equal(t, t0, h.c.gateReadings(q1, want, false)[src].At)
	h.c.removeGateReader(q1)
	h.c.removeGateReader(q2)
	require.False(t, h.clock.HasWaiters())
	h.c.pollGate(h.ctx, sourceItem(ns, src))
	require.Equal(t, 2, h.tools.count("fixture.check"))
	h.c.gateReadings(q1, map[admission.Source]bool{{Tool: "fixture.mark", Arguments: "{}"}: true}, false)
	h.c.pollGate(h.ctx, sourceItem(ns, admission.Source{Tool: "fixture.mark", Arguments: "{}"}))
	require.Zero(t, h.tools.count("fixture.mark"))
	h.c.forgetAll()
	require.False(t, h.clock.HasWaiters())
}

func TestQueueReservationSurvivesGapsAndEndsWithItsOwner(t *testing.T) {
	h := newHarness(t)
	q := h.createQueue(1)
	limit := &q.Spec.Limits[0]
	limit.Name, limit.Distinct, limit.ReserveUntilEnded = "groups", "entry.fields.group", "group"
	require.NoError(t, h.client.Update(h.ctx, q))
	h.applyProcedure("item", 1, strings.Replace(queueProcedure, "fields: {owner: alice}", "fields: {owner: alice, group: \"${ subject }\"}", 1))
	h.createRun("group-one", "group", "one")
	h.createRun("first", "item", "one")
	h.reconcile("first")
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("first")
	require.Equal(t, "uid-group-one", h.ledger().Status.Reservations[0].OwnerUID)
	h.tools.answer("fixture.check", text(`{"status":"done"}`))
	h.clock.Step(time.Minute)
	h.reconcile("first")
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	require.Zero(t, h.ledger().Status.Leased)
	require.Len(t, h.ledger().Status.Reservations, 1)
	h.restart()
	h.createRun("sibling", "item", "one")
	h.createRun("next", "item", "two")
	h.reconcile("next")
	h.reconcile("sibling")
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("next")
	h.reconcile("sibling")
	require.True(t, h.get("sibling").Status.Ended)
	require.Equal(t, "limit groups owner=alice 1/1", h.get("next").Status.Admission.Hold.Reason)
	owner := h.get("group-one")
	require.NoError(t, h.client.Delete(h.ctx, owner))
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("next")
	require.True(t, h.get("next").Status.Ended)
	require.Equal(t, "two", h.ledger().Status.Reservations[0].Value)
}

func TestIdleHoldMetricsNeedNoAdmissionWake(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("work", 1, queueProcedure)
	h.createQueue(0)
	h.createRun("r", "work", "one")
	h.reconcile("r")
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("r")
	rv := h.get("r").ResourceVersion
	before := h.points("muster.queue_admission_evaluations")
	require.Equal(t, map[string]float64{"/items per person/muster/starts": 1}, h.points("muster.queue_held"))
	h.clock.Step(6 * time.Hour)
	require.False(t, h.clock.HasWaiters())
	require.Zero(t, h.c.queue.Load().q.Len())
	require.Equal(t, before, h.points("muster.queue_admission_evaluations"))
	require.Equal(t, rv, h.get("r").ResourceVersion)
	require.Equal(t, map[string]float64{"muster/starts": 21600}, h.points("muster.queue_age"))
}

func TestTriggeredAndChildRunsWaitInTheQueueLikeAnyRun(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("work", 1, queueProcedure)
	h.applyProcedure("plain", 1, "mode: live\nstart: A\nstates:\n  A:\n    steps: [{call: fixture.mark}]\n    transitions: [{end: done}]\n")
	h.applyProcedure("parent", 1, "mode: live\nstart: A\nstates:\n  A:\n    steps: [{id: kids, run: work, subject: \"${ subject + '-kid' }\"}]\n    transitions: [{end: done}]\n")
	h.createQueue(0)
	// A Trigger names the queue and the fields on the run it creates.
	require.NoError(t, h.client.Create(h.ctx, &api.ProcedureRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "plain-one-1", UID: "uid-plain-one-1"},
		Spec: api.ProcedureRunSpec{Procedure: "plain", Subject: "one", Ordinal: 1, Queue: "starts",
			Fields: &apiextensionsv1.JSON{Raw: []byte(`{"class":"repair","owner":"alice"}`)}},
	}))
	h.reconcile("plain-one-1")
	h.createRun("p", "parent", "two")
	h.reconcile("p")
	kids := h.get("p").Status.Children["kids"]
	require.Len(t, kids, 1)
	// The fake client assigns no UID; the API server would.
	child := h.get(kids[0])
	child.UID = types.UID(kids[0])
	require.NoError(t, h.client.Update(h.ctx, child))
	h.reconcile(kids[0])
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("plain-one-1")
	h.reconcile(kids[0])
	for _, name := range []string{"plain-one-1", kids[0]} {
		a := h.get(name).Status.Admission
		require.NotNil(t, a, name)
		require.Equal(t, "limit items per person owner=alice 0/0", a.Hold.Reason, name)
	}
	require.Equal(t, "repair", h.get("plain-one-1").Status.Admission.Class)
	require.Zero(t, h.tools.count("fixture.mark"))
	q := h.ledger()
	q.Generation++
	q.Spec.Limits[0].Max = ptr.To(2)
	require.NoError(t, h.client.Update(h.ctx, q))
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("plain-one-1")
	h.reconcile(kids[0])
	require.True(t, h.get("plain-one-1").Status.Ended)
	require.Equal(t, "WORKING", h.get(kids[0]).Status.State)
	require.Equal(t, 2, h.tools.count("fixture.mark"))
}

func TestEmptyQueueObservesPolicyEdits(t *testing.T) {
	h := newHarness(t)
	h.createQueue(1)
	reconcile := func() *api.Queue {
		require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
		return h.ledger()
	}
	q := reconcile()
	require.Equal(t, q.Generation, q.Status.ObservedGeneration)
	q.Generation++
	q.Spec.Limits[0].Max = ptr.To(0)
	require.NoError(t, h.client.Update(h.ctx, q))
	q = reconcile()
	require.EqualValues(t, 2, q.Status.ObservedGeneration)
	require.Zero(t, q.Status.LedgerVersion)
	require.Equal(t, q.ResourceVersion, reconcile().ResourceVersion)
}
