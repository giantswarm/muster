package runs

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestDryRunEnsureRecordsOnChangeOnly(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"pro"}
	h.restart()

	title, estimate := "First title", 1
	h.serve("pro.get_issue_details", true, func(int, map[string]any) (*mcp.CallToolResult, error) {
		raw, _ := json.Marshal(map[string]any{"title": title, "estimate": estimate, "closed": false})
		return mcp.NewToolResultText(string(raw)), nil
	})
	h.serve("pro.update_issue_field", false, text(`{"ok":true}`))

	h.applyProcedure("sizing", 1, `
start: TRACK
observe:
  issue:
    tool: pro.get_issue_details
    args: {issue: "${ subject }"}
ensure:
  - id: size
    call: pro.update_issue_field
    args: {issue: "${ subject }", field: "Size", value: "${ issue.estimate >= 5 ? 'Large' : 'Small' }"}
states:
  TRACK:
    steps:
      - id: closed
        waitUntil: "issue.closed"
        deadline: 24h
        atDeadline: pass
    transitions:
      - end: done
`)
	h.createRun("size-1", "sizing", "org-a/items#30")
	h.reconcile("size-1")
	require.Len(t, h.heldRows("size-1"), 1)
	assert.Equal(t, "size", h.heldRows("size-1")[0].Step)

	// 30 unchanged polls, a title change that keeps Size == Small, and a restart record nothing more.
	for i := range 30 {
		if i == 15 {
			title = "Renamed title"
		}
		if i == 20 {
			h.restart()
		}
		h.clock.Step(time.Minute)
		h.drain()
		h.reconcile("size-1")
	}
	assert.Len(t, h.heldRows("size-1"), 1)
	assert.Zero(t, h.tools.count("pro.update_issue_field"))

	// Changing estimate to 5 flips Size to Large and records a second held write with a distinct key & observation version.
	estimate = 5
	h.clock.Step(time.Minute)
	h.drain()
	h.reconcile("size-1")

	held := h.heldRows("size-1")
	require.Len(t, held, 2)
	assert.Equal(t, "size", held[1].Step)
	assert.NotEqual(t, held[0].IdempotencyKey, held[1].IdempotencyKey)
	var obs0, obs1 map[string]string
	require.NoError(t, json.Unmarshal(held[0].ObservationVersions, &obs0))
	require.NoError(t, json.Unmarshal(held[1].ObservationVersions, &obs1))
	assert.NotEqual(t, obs0["issue"], obs1["issue"])
	assert.Equal(t, 2, h.get("size-1").Status.HeldWrites)
}

func TestDryRunChildRunsDryWithParentOrOwnDefinition(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"pro", "beekeeper"}
	h.restart()
	h.serve("pro.claim_issue", false, text(`{"won":true}`))
	h.serve("pro.open_pr", false, text(`{"pr":42}`))

	parentSpec := `
start: WORK
escalate: ESCALATED
states:
  WORK:
    steps:
      - id: claim
        call: pro.claim_issue
        args: {issue: "${ subject }"}
        dryRun: "{'won': true}"
      - id: changes
        run: child
        subject: "${ subject }/pr-1"
      - id: wait
        waitUntil: "changes.all(c, c.ended && c.outcome == 'done')"
        deadline: 1h
        atDeadline: escalate
    transitions:
      - when: "changes.exists(c, c.ended && c.outcome != 'done')"
        end: escalated
      - end: done
  ESCALATED:
    transitions: [{end: escalated}]
`
	childSpec := `
start: OPEN
states:
  OPEN:
    steps:
      - id: pr
        call: pro.open_pr
        args: {change: "${ subject }"}
    transitions:
      - end: done
`
	// Case 1: dry parent forces a live child to run dry.
	h.applyProcedure("parent-dry", 1, parentSpec)
	h.applyProcedure("child", 1, "mode: live\n"+childSpec)
	h.createRun("p-dry", "parent-dry", "org-a/items#40")
	h.reconcile("p-dry")
	childName := h.get("p-dry").Status.Children["changes"][0]
	cr := h.get(childName)
	cr.UID = types.UID(childName)
	require.NoError(t, h.client.Update(h.ctx, cr))
	h.reconcile(childName)
	h.reconcile("p-dry")

	c1 := h.get(childName)
	assert.True(t, c1.Spec.DryRun)
	assert.Equal(t, v1.ProcedureModeDryRun, c1.Status.Mode)
	assert.Equal(t, engine.OutcomeDryRun, c1.Status.Outcome)
	assert.Zero(t, h.tools.count("pro.claim_issue"))
	assert.Zero(t, h.tools.count("pro.open_pr"))
	p1 := h.get("p-dry")
	assert.Equal(t, engine.OutcomeDryRun, p1.Status.Outcome)
	require.NotNil(t, p1.Status.DryRun)
	require.NotNil(t, p1.Status.DryRun.StoppedAt)
	assert.Equal(t, "changes", p1.Status.DryRun.StoppedAt.Step)

	// Case 2: live parent calls claim for real; dry child ends dryRun and stops parent dryRun.
	h.applyProcedure("parent-live", 1, "mode: live\n"+parentSpec)
	h.applyProcedure("child", 2, childSpec)
	h.createRun("p-live", "parent-live", "org-a/items#41")
	h.reconcile("p-live")
	assert.Equal(t, 1, h.tools.count("pro.claim_issue"), "live parent runs its own write")
	child2Name := h.get("p-live").Status.Children["changes"][0]
	cr2 := h.get(child2Name)
	cr2.UID = types.UID(child2Name)
	require.NoError(t, h.client.Update(h.ctx, cr2))
	h.reconcile(child2Name)
	h.reconcile("p-live")

	c2 := h.get(child2Name)
	assert.False(t, c2.Spec.DryRun)
	assert.Equal(t, v1.ProcedureModeDryRun, c2.Status.Mode)
	assert.Equal(t, engine.OutcomeDryRun, c2.Status.Outcome)
	assert.Equal(t, "done", c2.Status.DryRun.WouldEnd)
	assert.Zero(t, h.tools.count("pro.open_pr"))

	p2 := h.get("p-live")
	assert.True(t, p2.Status.Ended)
	assert.Equal(t, v1.ProcedureModeLive, p2.Status.Mode)
	assert.Equal(t, engine.OutcomeDryRun, p2.Status.Outcome)
	require.NotNil(t, p2.Status.DryRun)
	require.NotNil(t, p2.Status.DryRun.StoppedAt)
	assert.Equal(t, "WORK", p2.Status.DryRun.StoppedAt.State)
	assert.Equal(t, "changes", p2.Status.DryRun.StoppedAt.Step)
	assert.Equal(t, engine.DryRunWhyUnknownResult, p2.Status.DryRun.StoppedAt.Why)
}

func TestDryRunLeaseReleasedAtEnd(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"beekeeper", "pro"}
	h.restart()
	h.serve("pro.ready", true, text(`{"go":false}`))
	h.serve("beekeeper.offer_task", false, text(`{"handle":"t-1"}`))
	h.serve("beekeeper.task", true, text(`{"ended":false}`))

	q := &v1.Queue{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "starts", Generation: 1},
		Spec: v1.QueueSpec{
			Limits: []v1.QueueLimit{{Name: "items per person", Key: "entry.fields.owner", Max: ptr.To(1)}},
		},
	}
	require.NoError(t, h.client.Create(h.ctx, q))
	h.applyProcedure("queued-dry", 1, `
start: WAIT_READY
escalate: ESCALATED
queue: starts
states:
  WAIT_READY:
    steps:
      - id: ready
        observe: pro.ready
        args: {subject: "${ subject }"}
        waitUntil: "ready.go"
        deadline: 1h
        atDeadline: escalate
      - id: impl
        start: beekeeper.offer_task
        follow: beekeeper.task
        args: {subject: "${ subject }"}
    transitions:
      - end: done
  ESCALATED:
    transitions: [{end: escalated}]
`)
	for _, name := range []string{"dave-1", "dave-2"} {
		require.NoError(t, h.client.Create(h.ctx, &v1.ProcedureRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("uid-" + name)},
			Spec:       v1.ProcedureRunSpec{Procedure: "queued-dry", Subject: name, Queue: "starts", Fields: &ext.JSON{Raw: []byte(`{"owner":"dave"}`)}},
		}))
	}
	h.reconcile("dave-1")
	h.reconcile("dave-2")
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("dave-1")
	h.reconcile("dave-2")

	assert.True(t, h.get("dave-1").Status.Admission.Admitted)
	require.NotNil(t, h.get("dave-2").Status.Admission.Hold)
	assert.Contains(t, h.get("dave-2").Status.Admission.Hold.Reason, "items per person")

	// Let dave-1 advance to start -> ends dryRun -> releases lease -> dave-2 is admitted.
	h.serve("pro.ready", true, text(`{"go":true}`))
	h.clock.Step(time.Minute)
	h.reconcile("dave-1")
	assert.True(t, h.get("dave-1").Status.Ended)
	assert.Equal(t, engine.OutcomeDryRun, h.get("dave-1").Status.Outcome)
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
	h.reconcile("dave-2")
	assert.True(t, h.get("dave-2").Status.Ended)
	assert.Equal(t, engine.OutcomeDryRun, h.get("dave-2").Status.Outcome)
	assert.Equal(t, engine.DryRunWhyStartWouldFollow, h.get("dave-2").Status.DryRun.StoppedAt.Why)
}

func TestDryRunGoingLiveAffectsNewRuns(t *testing.T) {
	h := newHarness(t)
	registerPrincipals(t)
	h.trustedServers = []string{"pro"}
	h.restart()

	item3Ready := false
	h.serve("pro.list_items", true, text(`{"items":[{"id":"item-1","v":"v1"},{"id":"item-2","v":"v1"},{"id":"item-3","v":"v1"}]}`))
	h.serve("pro.check_item", true, func(_ int, args map[string]any) (*mcp.CallToolResult, error) {
		if args["id"] == "item-3" && !item3Ready {
			return mcp.NewToolResultText(`{"ready":false}`), nil
		}
		return mcp.NewToolResultText(`{"ready":true}`), nil
	})
	h.serve("pro.apply", false, text(`{"applied":true}`))

	spec := `
start: WORK
escalate: ESCALATED
states:
  WORK:
    steps:
      - id: ready
        observe: pro.check_item
        args: {id: "${ subject }"}
        waitUntil: "ready.ready"
        deadline: 1h
        atDeadline: escalate
      - id: apply
        call: pro.apply
        args: {id: "${ subject }"}
    transitions:
      - end: done
  ESCALATED:
    transitions: [{end: escalated}]
`
	h.applyProcedure("rollout", 1, spec)
	tr := &v1.Trigger{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "board", Generation: 1},
		Spec: v1.TriggerSpec{
			Procedure: "rollout", Subject: "item.id",
			Source: v1.TriggerSource{Tool: "pro.list_items", Items: "result.items", Key: "item.id", Version: "item.v"},
		},
	}
	require.NoError(t, h.client.Create(h.ctx, tr))
	require.NoError(t, h.c.reconcileTrigger(h.ctx, item{kindTrigger, key("board")}))

	listRuns := func() []v1.ProcedureRun {
		var l v1.ProcedureRunList
		require.NoError(t, h.client.List(h.ctx, &l))
		return l.Items
	}
	reconcileAll := func() {
		for _, r := range listRuns() {
			if r.UID == "" {
				cur := h.get(r.Name)
				cur.UID = types.UID("uid-" + r.Name)
				require.NoError(t, h.client.Update(h.ctx, cur))
			}
			h.reconcile(r.Name)
		}
	}
	reconcileAll()
	require.Len(t, listRuns(), 3)
	assert.Zero(t, h.tools.count("pro.apply"))

	// Switch the Procedure to mode: live. Items 1 & 2 (already ended dryRun) start live once without version change;
	// item 3 stays open in dryRun on rev 1.
	h.applyProcedure("rollout", 2, "mode: live\n"+spec)
	h.clock.Step(time.Minute)
	require.NoError(t, h.c.reconcileTrigger(h.ctx, item{kindTrigger, key("board")}))
	reconcileAll()
	require.Len(t, listRuns(), 5, "items 1 and 2 start one live run each while item 3 is still open dry")
	assert.Equal(t, 2, h.tools.count("pro.apply"))

	// Finish item 3's dry run; next poll starts one live run for item 3.
	item3Ready = true
	h.clock.Step(time.Minute)
	reconcileAll()
	assert.Equal(t, 2, h.tools.count("pro.apply"), "item 3's original run stays dry even after rev 2 went live")
	require.NoError(t, h.c.reconcileTrigger(h.ctx, item{kindTrigger, key("board")}))
	reconcileAll()
	require.Len(t, listRuns(), 6)
	assert.Equal(t, 3, h.tools.count("pro.apply"))

	// Ten more polls start nothing more.
	for range 10 {
		h.clock.Step(time.Minute)
		require.NoError(t, h.c.reconcileTrigger(h.ctx, item{kindTrigger, key("board")}))
	}
	assert.Len(t, listRuns(), 6)

	// Verify core_procedure_run_list filters by subject and returns uid, heldWrites and dryRun.
	tools := runToolProvider(h, true)
	res, err := tools.ExecuteTool(h.ctx, api.ProcedureRunList, map[string]any{"procedure": "rollout", "subject": "item-1"})
	require.NoError(t, err)
	views := res.StructuredContent.(map[string]any)["runs"].([]runView)
	require.Len(t, views, 2)
	var sawDry bool
	for _, it := range views {
		assert.NotEmpty(t, it.UID)
		if it.Mode == v1.ProcedureModeDryRun {
			sawDry = true
			assert.Equal(t, 1, it.HeldWrites)
			assert.NotNil(t, it.DryRun)
		}
	}
	assert.True(t, sawDry)
}
