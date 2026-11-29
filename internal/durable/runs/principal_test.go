package runs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func orgPrincipal(org string) api.OrganizationPrincipal {
	return api.OrganizationPrincipal{
		Organization:    org,
		Namespace:       org,
		ClientID:        org + "-principal",
		Issuer:          "https://dex.example.com",
		Toolset:         []string{"server:" + org + "/notes"},
		MusterNamespace: ns,
	}
}

func (h *harness) applyProcedureIn(namespace, name string, generation int64, src string) *v1.Procedure {
	h.t.Helper()
	var spec v1.ProcedureSpec
	require.NoError(h.t, yaml.Unmarshal([]byte(src), &spec))
	proc := &v1.Procedure{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("uid-" + namespace + "-" + name), Generation: generation},
		Spec:       spec,
	}
	require.NoError(h.t, h.client.Create(h.ctx, proc))
	require.NoError(h.t, h.c.ReconcileProcedure(h.ctx, types.NamespacedName{Namespace: namespace, Name: name}))
	require.NoError(h.t, h.client.Get(h.ctx, types.NamespacedName{Namespace: namespace, Name: name}, proc))
	require.Equal(h.t, generation, proc.Status.CurrentRevision, "procedure %s/%s failed to accept: %+v", namespace, name, proc.Status.Conditions)
	return proc
}

func (h *harness) createRunIn(namespace, name, procedure, subject string) *v1.ProcedureRun {
	h.t.Helper()
	run := &v1.ProcedureRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("uid-" + namespace + "-" + name)},
		Spec:       v1.ProcedureRunSpec{Procedure: procedure, Subject: subject},
	}
	require.NoError(h.t, h.client.Create(h.ctx, run))
	return run
}

func (h *harness) reconcileIn(namespace, name string) Requeue {
	h.t.Helper()
	k := types.NamespacedName{Namespace: namespace, Name: name}
	for range 10 {
		req, err := h.c.ReconcileRun(h.ctx, k)
		require.NoError(h.t, err)
		if req != RequeueNow {
			return req
		}
	}
	h.t.Fatalf("run %s/%s keeps asking to be reconciled at once", namespace, name)
	return RequeueNone
}

func (h *harness) getIn(namespace, name string) *v1.ProcedureRun {
	h.t.Helper()
	run := &v1.ProcedureRun{}
	require.NoError(h.t, h.client.Get(h.ctx, types.NamespacedName{Namespace: namespace, Name: name}, run))
	return run
}

// Encodes principal-accepted-only-for-its-organization: org-a's trigger polls
// and its run calls as client:org-a-principal; org-b's server and namespace
// receive nothing, and a run in org-a cannot resolve tools of org-b or muster.
func TestOrganizationPrincipalRunsAndTriggersIsolatedPerOrganization(t *testing.T) {
	h := newHarness(t)
	h.tools.setPrincipal(orgPrincipal("org-a"))
	h.tools.setPrincipal(orgPrincipal("org-b"))

	h.tools.serveIn("org-a", "a-notes.list_notes", true, text(`{"notes":[{"id":"n1","updatedAt":"2026-11-23T08:00:00Z"}]}`))
	h.tools.serveIn("org-a", "a-notes.add_note", false, text(`{"added":true}`))
	h.tools.serveIn("org-b", "b-notes.add_note", false, text(`{"added":true}`))

	const noteProcA = `
mode: live
start: NOTING
escalate: ESCALATED
states:
  NOTING:
    steps:
      - call: a-notes.add_note
        args: {text: "${ subject }"}
    transitions: [{end: done}]
  ESCALATED:
    transitions: [{end: escalated}]
`
	const noteProcB = `
mode: live
start: NOTING
states:
  NOTING:
    steps:
      - call: b-notes.add_note
        args: {text: "${ subject }"}
    transitions: [{end: done}]
`
	h.applyProcedureIn("org-a", "note", 1, noteProcA)
	h.applyProcedureIn("org-b", "note", 1, noteProcB)

	trigger := &v1.Trigger{
		ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "notes", Generation: 1},
		Spec: v1.TriggerSpec{
			Procedure: "note",
			Subject:   "'notes/' + item.id",
			Source: v1.TriggerSource{
				Tool: "a-notes.list_notes", Items: "result.notes", Key: "item.id", Version: "item.updatedAt",
				Args: &apiextensionsv1.JSON{Raw: []byte(`{"board":"main"}`)},
			},
		},
	}
	require.NoError(t, h.client.Create(h.ctx, trigger))
	require.NoError(t, h.c.reconcileTrigger(h.ctx, item{kind: kindTrigger, key: types.NamespacedName{Namespace: "org-a", Name: "notes"}}))

	var orgARuns v1.ProcedureRunList
	require.NoError(t, h.client.List(h.ctx, &orgARuns, ctrlclient.InNamespace("org-a")))
	require.Len(t, orgARuns.Items, 1)
	run := &orgARuns.Items[0]
	assert.Equal(t, "notes/n1", run.Spec.Subject)

	run.UID = "uid-org-a-triggered"
	require.NoError(t, h.client.Update(h.ctx, run))
	assert.Equal(t, RequeueNone, h.reconcileIn("org-a", run.Name))
	got := h.getIn("org-a", run.Name)
	assert.True(t, got.Status.Ended)
	assert.Equal(t, "done", got.Status.Outcome)

	polls := h.tools.requestsIn("org-a", "a-notes.list_notes")
	require.Len(t, polls, 1)
	assert.Equal(t, "client:org-a-principal", polls[0].as)

	adds := h.tools.requestsIn("org-a", "a-notes.add_note")
	require.Len(t, adds, 1)
	assert.Equal(t, "client:org-a-principal", adds[0].as)
	assert.Equal(t, "notes/n1", adds[0].args["text"])

	rows, err := h.memory.List(h.ctx, string(got.UID))
	require.NoError(t, err)
	var called []history.Entry
	for _, r := range rows {
		if r.Kind == history.KindCalled {
			called = append(called, r)
		}
	}
	require.Len(t, called, 1)
	assert.Equal(t, "a-notes.add_note", called[0].Tool)
	assert.Equal(t, "client:org-a-principal", called[0].Principal)
	assert.Equal(t, "org-a", called[0].Namespace)

	assert.Empty(t, h.tools.callsIn("org-b"))
	var orgBRuns v1.ProcedureRunList
	require.NoError(t, h.client.List(h.ctx, &orgBRuns, ctrlclient.InNamespace("org-b")))
	assert.Empty(t, orgBRuns.Items)

	h.applyProcedureIn("org-a", "cross", 1, `
mode: live
start: TRY
states:
  TRY:
    steps: [{call: b-notes.add_note, args: {text: "across"}}]
    transitions: [{end: done}]
`)
	h.createRunIn("org-a", "cross-1", "cross", "s1")
	assert.Equal(t, RequeueBackoff, h.reconcileIn("org-a", "cross-1"))
	assert.Empty(t, h.tools.callsIn("org-b"))
}

// Verifies every effectful call kind (call, ensure, start, ask delivery,
// task cancel, onCancel) acts as the organization's principal and records
// client:<id> in history, while ask answer (klaus.decision) stays as muster.
func TestOrganizationPrincipalAllEffectfulCallsAndMusterFollows(t *testing.T) {
	h := newHarness(t)
	h.tools.setPrincipal(orgPrincipal("org-a"))
	h.tools.serveIn("org-a", "board.sync", false, text(`{"synced":true}`))
	h.tools.serveIn("org-a", "notes.add", false, text(`{"added":true}`))
	h.tools.serveIn("org-a", "runner.start", false, text(`{"handle":"task-1"}`))
	h.tools.serveIn("org-a", "runner.cancel", false, text(`{"cancelled":true}`))
	h.tools.serveIn("org-a", "klaus.create_decision", false, text(`{"decision":"dec-1"}`))
	h.tools.serveIn("org-a", "klaus.decision", true, text(`{"state":"open"}`))
	h.tools.serveIn("org-a", "audit.cancelled", false, text(`{"logged":true}`))

	h.applyProcedureIn("org-a", "lifecycle", 1, `
mode: live
start: WORK
ensure:
  - {id: synced, call: board.sync, args: {item: "${ subject }"}}
onCancel:
  - {id: cleanup, call: audit.cancelled, args: {reason: "${ run.cancelReason }"}}
states:
  WORK:
    steps:
      - {id: note, call: notes.add, args: {text: "${ subject }"}}
      - {id: task, start: runner.start, follow: runner.status, cancel: runner.cancel, args: {item: "${ subject }"}}
      - id: approve
        ask: maintainer
        question: Proceed?
        options: [yes, no]
        deadline: 1h
        atDeadline: escalate
    transitions:
      - {end: done}
`)
	h.createRunIn("org-a", "r1", "lifecycle", "item/1")
	assert.Equal(t, RequeueNone, h.reconcileIn("org-a", "r1"))

	run := h.getIn("org-a", "r1")
	run.Annotations = map[string]string{CancelAnnotation: "operator cancelled"}
	require.NoError(t, h.client.Update(h.ctx, run))
	assert.Equal(t, RequeueNone, h.reconcileIn("org-a", "r1"))
	run = h.getIn("org-a", "r1")
	assert.True(t, run.Status.Ended)
	assert.Equal(t, "cancelled", run.Status.Outcome)

	for _, ref := range []string{"board.sync", "notes.add", "runner.start", "klaus.create_decision", "runner.cancel", "audit.cancelled"} {
		calls := h.tools.requestsIn("org-a", ref)
		require.NotEmpty(t, calls, ref)
		for _, c := range calls {
			assert.Equal(t, "client:org-a-principal", c.as, ref)
		}
	}
	decisionPolls := h.tools.requestsIn("org-a", "klaus.decision")
	require.NotEmpty(t, decisionPolls)
	for _, c := range decisionPolls {
		assert.Empty(t, c.as, "klaus.decision stays as muster")
	}

	rows, err := h.memory.List(h.ctx, "uid-org-a-r1")
	require.NoError(t, err)
	calledCount := 0
	for _, row := range rows {
		if row.Kind == history.KindCalled {
			calledCount++
			assert.Equal(t, "client:org-a-principal", row.Principal, row.Tool)
		}
		assert.NotContains(t, string(row.Arguments), "Bearer")
	}
	assert.Equal(t, 6, calledCount)
	rawStatus, err := json.Marshal(run.Status)
	require.NoError(t, err)
	assert.NotContains(t, string(rawStatus), "Bearer")
}

// Encodes principal-bound-to-its-toolset and principal-refused-where-a-person-is-needed:
// outside-toolset, needs-person, and permanent ActAs errors are permanent
// refusals held across restarts and clock advances, immune to step classify rules.
func TestOrganizationPrincipalRefusalsArePermanentAndHeldAcrossRestarts(t *testing.T) {
	t.Run("outside-toolset refusal held across restart", func(t *testing.T) {
		h := newHarness(t)
		h.tools.setPrincipal(orgPrincipal("org-a"))
		h.tools.serveIn("org-a", "notes.add_note", false, text(`{"added":true}`))
		deployRefusal := &api.OrganizationPrincipalCallRefusal{
			Tool:   "x_org-a_deploy_deploy",
			Kind:   api.OrganizationPrincipalCallOutsideToolset,
			Reason: `tool "x_org-a_deploy_deploy" is outside the toolset [tool:x_org-a_notes_list_notes, tool:x_org-a_notes_add_note] bound to the session`,
		}
		h.tools.serveIn("org-a", "deploy.deploy", false, func(int, map[string]any) (*mcp.CallToolResult, error) {
			return nil, deployRefusal
		})
		h.applyProcedureIn("org-a", "release", 1, `
mode: live
start: NOTING
escalate: ESCALATED
states:
  NOTING:
    steps:
      - {id: noted, call: notes.add_note, args: {text: "${ 'releasing ' + subject }"}}
    transitions: [{to: DEPLOYING}]
  DEPLOYING:
    steps:
      - {id: deployed, call: deploy.deploy, args: {version: "${ subject }"}}
    transitions: [{end: done}]
  ESCALATED:
    transitions: [{end: escalated}]
`)
		h.createRunIn("org-a", "rel-1", "release", "v1.2.3")
		assert.Equal(t, RequeueNone, h.reconcileIn("org-a", "rel-1"))

		run := h.getIn("org-a", "rel-1")
		assert.Equal(t, "DEPLOYING", run.Status.State)
		assert.False(t, run.Status.Ended)
		require.Len(t, run.Status.Refusals, 1)
		assert.Equal(t, "deployed", run.Status.Refusals[0].Step)
		assert.Equal(t, t0, run.Status.Refusals[0].Since.UTC())
		assert.Contains(t, run.Status.Refusals[0].Reason, "is outside the toolset")
		assert.Len(t, h.tools.requestsIn("org-a", "deploy.deploy"), 1)

		h.restart()
		h.clock.Step(time.Hour)
		assert.Equal(t, RequeueNone, h.reconcileIn("org-a", "rel-1"))
		after := h.getIn("org-a", "rel-1")
		assert.Equal(t, "DEPLOYING", after.Status.State)
		assert.Equal(t, t0, after.Status.Refusals[0].Since.UTC())
		assert.Len(t, h.tools.requestsIn("org-a", "deploy.deploy"), 1)

		rows, err := h.memory.List(h.ctx, "uid-org-a-rel-1")
		require.NoError(t, err)
		var deployRows []history.Entry
		for _, r := range rows {
			if r.Kind == history.KindCalled && r.Tool == "deploy.deploy" {
				deployRows = append(deployRows, r)
			}
		}
		require.Len(t, deployRows, 1)
		assert.Equal(t, "refusal", deployRows[0].Outcome)
		assert.Equal(t, "client:org-a-principal", deployRows[0].Principal)
	})

	t.Run("needs-person refusal cannot be overridden by step classify rules", func(t *testing.T) {
		h := newHarness(t)
		h.tools.setPrincipal(orgPrincipal("org-a"))
		h.tools.serveIn("org-a", "notes.add_note", false, func(int, map[string]any) (*mcp.CallToolResult, error) {
			return nil, &api.OrganizationPrincipalCallRefusal{
				Tool:   "x_org-a_notes_add_note",
				Kind:   api.OrganizationPrincipalCallNeedsPerson,
				Reason: "server org-a/notes needs a person's sign-in, which needs a person: client:org-a-principal, the principal of organization org-a, is no person",
			}
		})
		h.applyProcedureIn("org-a", "override", 1, `
mode: live
start: CALLING
states:
  CALLING:
    steps:
      - id: note
        call: notes.add_note
        args: {text: "hi"}
        classify:
          transient: {when: "error.class == 'refusal'"}
    transitions: [{end: done}]
`)
		h.createRunIn("org-a", "r-override", "override", "s1")
		assert.Equal(t, RequeueNone, h.reconcileIn("org-a", "r-override"))
		run := h.getIn("org-a", "r-override")
		assert.False(t, run.Status.Ended)
		require.Len(t, run.Status.Refusals, 1)
		assert.Contains(t, run.Status.Refusals[0].Reason, "which needs a person")
		assert.Len(t, h.tools.requestsIn("org-a", "notes.add_note"), 1)
	})

	t.Run("permanent ActAs error becomes refusal without retry", func(t *testing.T) {
		h := newHarness(t)
		h.tools.setPrincipal(orgPrincipal("org-a"))
		h.tools.serveIn("org-a", "notes.add", false, text(`{"added":true}`))
		h.tools.actAsHook = func(ctx context.Context, namespace string, _ int) (context.Context, api.OrganizationPrincipal, error) {
			return nil, api.OrganizationPrincipal{}, errors.New("organizationPrincipals org-a names no clientSecret")
		}
		h.applyProcedureIn("org-a", "p", 1, `
mode: live
start: CALLING
states:
  CALLING:
    steps: [{id: add, call: notes.add, args: {text: "x"}}]
    transitions: [{end: done}]
`)
		h.createRunIn("org-a", "r-secret", "p", "s1")
		assert.Equal(t, RequeueNone, h.reconcileIn("org-a", "r-secret"))
		run := h.getIn("org-a", "r-secret")
		assert.False(t, run.Status.Ended)
		require.Len(t, run.Status.Refusals, 1)
		assert.Contains(t, run.Status.Refusals[0].Reason, "no clientSecret")
		assert.Equal(t, 1, h.tools.actAsCount("org-a"), "permanent ActAs error is not retried")
		assert.Empty(t, h.tools.callsIn("org-a"))
	})
}
