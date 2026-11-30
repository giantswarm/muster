package runs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/admission"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestDryRunSourceToolMustBeRead(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"pro"}
	h.restart()
	h.serve("pro.pop_inbox", false, text(`{"items":[{"id":"i1","v":"1"}]}`))
	h.serve("vendor-notes.list_notes", true, text(`{"ready":false}`))

	h.applyProcedure("dry-p", 1, `
start: WAIT
escalate: ESCALATED
states:
  WAIT:
    steps:
      - id: notes
        observe: vendor-notes.list_notes
        args: {board: "roadmap"}
        waitUntil: "notes.ready"
        deadline: 10m
        atDeadline: escalate
    transitions: [{end: done}]
  ESCALATED:
    transitions: [{end: escalated}]
`)
	h.applyProcedure("live-p", 1, `
mode: live
start: WAIT
states:
  WAIT:
    steps:
      - id: notes
        observe: vendor-notes.list_notes
        args: {board: "roadmap"}
        waitUntil: "notes.ready"
        deadline: 10m
        atDeadline: pass
    transitions: [{end: done}]
`)
	// Triggers targeting both dry and live refuse a non-read-only source tool.
	for name, proc := range map[string]string{"tr-dry": "dry-p", "tr-live": "live-p"} {
		tr := &v1.Trigger{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Generation: 1},
			Spec: v1.TriggerSpec{
				Procedure: proc, Subject: "item.id",
				Source: v1.TriggerSource{Tool: "pro.pop_inbox", Items: "result.items", Key: "item.id", Version: "item.v"},
			},
		}
		require.NoError(t, h.client.Create(h.ctx, tr))
		require.NoError(t, h.c.reconcileTrigger(h.ctx, item{kindTrigger, key(name)}))
		var got v1.Trigger
		require.NoError(t, h.client.Get(h.ctx, key(name), &got))
		require.NotNil(t, got.Status.Condition)
		assert.Equal(t, triggers.ConditionSourceRefused, got.Status.Condition.Type)
		assert.Contains(t, got.Status.Condition.Reason, "pro.pop_inbox")
		assert.Contains(t, got.Status.Condition.Reason, "readOnlyHint is false")
	}
	assert.Zero(t, h.tools.count("pro.pop_inbox"))

	// Untrusted readOnly source: refused on dry run (HintNotTrusted), keeps deadline, 0 calls.
	h.createRun("notes-dry", "dry-p", "roadmap")
	h.reconcile("notes-dry")
	dry := h.get("notes-dry")
	cond := meta.FindStatusCondition(dry.Status.Conditions, ConditionSourceRefused)
	require.NotNil(t, cond)
	assert.Equal(t, triggers.ReasonHintNotTrusted, cond.Reason)
	assert.Contains(t, cond.Message, "trustedServers")
	assert.Zero(t, dry.Status.HeldWrites)
	assert.Zero(t, h.tools.count("vendor-notes.list_notes"))

	// Named observation on untrusted server is also refused in dry run.
	h.applyProcedure("named-dry", 1, `
start: WAIT
escalate: ESCALATED
observe:
  notes:
    tool: vendor-notes.list_notes
    args: {board: "roadmap"}
states:
  WAIT:
    steps:
      - id: w
        waitUntil: "notes.ready"
        deadline: 10m
        atDeadline: escalate
    transitions: [{end: done}]
  ESCALATED:
    transitions: [{end: escalated}]
`)
	h.createRun("named-1", "named-dry", "roadmap")
	h.reconcile("named-1")
	namedCond := meta.FindStatusCondition(h.get("named-1").Status.Conditions, ConditionSourceRefused)
	require.NotNil(t, namedCond)
	assert.Equal(t, triggers.ReasonHintNotTrusted, namedCond.Reason)
	assert.Zero(t, h.tools.count("vendor-notes.list_notes"))

	// Live run polls the untrusted readOnly source freely across its 10m deadline.
	h.createRun("notes-live", "live-p", "roadmap")
	h.reconcile("notes-live")
	assert.Equal(t, 1, h.tools.count("vendor-notes.list_notes"))
	assert.Nil(t, meta.FindStatusCondition(h.get("notes-live").Status.Conditions, ConditionSourceRefused))
	for range 10 {
		h.clock.Step(time.Minute)
		h.drain()
	}
	assert.Equal(t, 11, h.tools.count("vendor-notes.list_notes"))
	assert.True(t, h.get("notes-live").Status.Ended)
	assert.False(t, h.get("notes-dry").Status.Ended, "dry run keeps waiting without firing deadline while SourceRefused")

	// Dry-only queue gate refuses untrusted source tool.
	gateQ := &v1.Queue{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gated", Generation: 1},
		Spec: v1.QueueSpec{
			Gates: []v1.QueueGate{{Name: "notes", Tool: "vendor-notes.list_notes", Args: &ext.JSON{Raw: []byte(`{}`)}, Pass: "result.ready", MaxAge: "5m", Reason: "notes not ready"}},
		},
	}
	require.NoError(t, h.client.Create(h.ctx, gateQ))
	h.createRun("gated-dry", "dry-p", "roadmap")
	r := h.get("gated-dry")
	r.Spec.Queue = "gated"
	require.NoError(t, h.client.Update(h.ctx, r))
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("gated")))
	assert.Equal(t, 11, h.tools.count("vendor-notes.list_notes"), "untrusted gate is not polled for dry-only queue")
}

func TestADryRunTrustsOnlyMustersOwnAndConfiguredServers(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"pro"}
	h.restart()
	assert.True(t, h.c.trusts("pro", api.ServerTool{}))
	assert.True(t, h.c.trusts("muster", api.ServerTool{Builtin: true}), "muster's own list_runs")
	assert.False(t, h.c.trusts("muster", api.ServerTool{}), "a server an organization names muster")
	assert.False(t, h.c.trusts("vendor", api.ServerTool{}))
}

func TestADryQueueSeesOnlyATrustedGatesReading(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"pro"}
	h.restart()
	h.serve("vendor.capacity", true, text(`{"open":true}`))
	h.serve("pro.capacity", true, text(`{"open":true}`))
	live, dry := item{kindQueue, key("live")}, item{kindQueue, key("dry")}
	untrusted := admission.Source{Tool: "vendor.capacity", Arguments: "{}"}
	trusted := admission.Source{Tool: "pro.capacity", Arguments: "{}"}

	h.c.gateReadings(dry, map[admission.Source]bool{untrusted: true, trusted: true}, true)
	h.c.pollGate(h.ctx, sourceItem(ns, untrusted))
	h.c.pollGate(h.ctx, sourceItem(ns, trusted))
	assert.Zero(t, h.tools.count("vendor.capacity"), "a gate only dry queues read is not polled on an untrusted server")
	got := h.c.gateReadings(dry, map[admission.Source]bool{untrusted: true, trusted: true}, true)
	assert.Contains(t, got, trusted)
	assert.NotContains(t, got, untrusted)

	// A live queue's poll of the same gate is no reading for a dry one.
	h.c.gateReadings(live, map[admission.Source]bool{untrusted: true}, false)
	h.c.pollGate(h.ctx, sourceItem(ns, untrusted))
	assert.Equal(t, 1, h.tools.count("vendor.capacity"))
	assert.Contains(t, h.c.gateReadings(live, map[admission.Source]bool{untrusted: true}, false), untrusted)
	assert.NotContains(t, h.c.gateReadings(dry, map[admission.Source]bool{untrusted: true, trusted: true}, true), untrusted)
}
