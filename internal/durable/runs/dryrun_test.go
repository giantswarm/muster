package runs

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func (h *harness) serveHints(name string, readOnly bool, destructive, idempotent *bool, answer answerFunc) {
	h.t.Helper()
	h.tools.mu.Lock()
	h.tools.readOnly[name] = readOnly
	h.tools.destructive[name] = destructive
	h.tools.idempotent[name] = idempotent
	h.tools.answers[name] = answer
	h.tools.mu.Unlock()
}

func (h *harness) heldRows(runName string) []history.Entry {
	h.t.Helper()
	run := h.get(runName)
	entries, err := h.memory.List(h.ctx, string(run.UID))
	require.NoError(h.t, err)
	var out []history.Entry
	for _, e := range entries {
		if e.Kind == history.KindHeld {
			out = append(out, e)
		}
	}
	return out
}

func boolPtr(v bool) *bool { return &v }

func TestDryRunRecordsWouldBeWrites(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"pro", "klaus"}
	h.restart()
	h.serve("pro.get_issue_details", true, text(`{"issue":"org-a/items#1","title":"Check login","severity":"high"}`))
	h.serveHints("pro.update_issue_field", false, boolPtr(false), boolPtr(true), text(`{"updated":true}`))
	h.serveHints("klaus.post", false, boolPtr(false), boolPtr(false), text(`{"posted":true}`))

	h.applyProcedure("triage", 1, `
start: TRIAGE
observe:
  issue:
    tool: pro.get_issue_details
    args: {issue: "${ subject }"}
states:
  TRIAGE:
    steps:
      - id: priority
        decide: priority
        type: choice
        options: [P0, P1]
        mode: rule
        rule: "issue.severity == 'high' ? 'P0' : 'P1'"
      - id: setPriority
        call: pro.update_issue_field
        args: {issue: "${ subject }", field: "Priority", value: "${ priority.answer }"}
      - id: announce
        call: klaus.post
        args: {channel: "triage", text: "${ subject }: ${ priority.answer }"}
      - id: missingTool
        call: vendor.notify
        args: {issue: "${ subject }"}
    transitions:
      - end: triaged
`)
	h.createRun("triage-1", "triage", "org-a/items#1")
	h.reconcile("triage-1")

	run := h.get("triage-1")
	assert.True(t, run.Status.Ended)
	assert.Equal(t, v1.ProcedureModeDryRun, run.Status.Mode)
	assert.Equal(t, engine.OutcomeDryRun, run.Status.Outcome)
	assert.Equal(t, 3, run.Status.HeldWrites)
	require.NotNil(t, run.Status.DryRun)
	assert.Equal(t, "triaged", run.Status.DryRun.WouldEnd)
	assert.Nil(t, run.Status.DryRun.StoppedAt)
	assert.Equal(t, 1, h.tools.count("pro.get_issue_details"), "observation runs for real")
	assert.Zero(t, h.tools.count("pro.update_issue_field"), "write is held")
	assert.Zero(t, h.tools.count("klaus.post"), "write is held")

	held := h.heldRows("triage-1")
	require.Len(t, held, 3)
	assert.Equal(t, "setPriority", held[0].Step)
	assert.Equal(t, "pro", held[0].Server)
	assert.Equal(t, engine.HeldNotReadOnly, held[0].Outcome)
	assert.Equal(t, "dryRun", held[0].Mode)
	assert.NotEmpty(t, held[0].IdempotencyKey)
	require.NotNil(t, held[0].Listed)
	assert.True(t, *held[0].Listed)
	require.NotNil(t, held[0].Destructive)
	assert.False(t, *held[0].Destructive)
	require.NotNil(t, held[0].Idempotent)
	assert.True(t, *held[0].Idempotent)
	var obs map[string]string
	require.NoError(t, json.Unmarshal(held[0].ObservationVersions, &obs))
	assert.NotEmpty(t, obs["issue"])

	assert.Equal(t, "announce", held[1].Step)
	assert.Equal(t, "klaus", held[1].Server)
	assert.NotEqual(t, held[0].IdempotencyKey, held[1].IdempotencyKey)

	assert.Equal(t, "missingTool", held[2].Step)
	assert.Equal(t, "vendor", held[2].Server)
	assert.Equal(t, engine.HeldNotListed, held[2].Outcome)
	require.NotNil(t, held[2].Listed)
	assert.False(t, *held[2].Listed)
	require.NotNil(t, held[2].Destructive)
	assert.True(t, *held[2].Destructive, "unlisted tool carries MCP default destructive=true")
	require.NotNil(t, held[2].Idempotent)
	assert.False(t, *held[2].Idempotent)

	// Single counter series keyed by mode/namespace/procedure.
	assert.EqualValues(t, 3, h.points("muster.procedure_held_writes")["dryRun/"+ns+"/triage"])
}

func TestDryRunUnannotatedToolAndRefusedReadOnly(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"pro"}
	h.restart()
	h.serveHints("pro.inspect_board", false, nil, nil, text(`{"ok":true}`))

	spec := `
start: PREPARING
states:
  PREPARING:
    steps:
      - id: inspect
        call: pro.inspect_board
        args: {board: "roadmap"}
    transitions:
      - end: done
`
	proc := h.applyProcedure("board-check", 1, spec)
	require.Equal(t, int64(1), proc.Status.CurrentRevision)

	h.createRun("check-1", "board-check", "roadmap")
	h.reconcile("check-1")
	run := h.get("check-1")
	assert.True(t, run.Status.Ended)
	assert.Equal(t, engine.OutcomeDryRun, run.Status.Outcome)
	assert.Zero(t, h.tools.count("pro.inspect_board"))
	held := h.heldRows("check-1")
	require.Len(t, held, 1)
	assert.Equal(t, engine.HeldNotReadOnly, held[0].Outcome)
	require.NotNil(t, held[0].Destructive)
	assert.True(t, *held[0].Destructive, "unannotated tool defaults to destructive")
	require.NotNil(t, held[0].Idempotent)
	assert.False(t, *held[0].Idempotent)

	// Revision 2 declaring readOnly: true on the step must be refused while rev 1 stays current.
	refusedSpec := `
start: PREPARING
states:
  PREPARING:
    steps:
      - id: inspect
        call: pro.inspect_board
        readOnly: true
        args: {board: "roadmap"}
    transitions:
      - end: done
`
	proc = h.applyProcedure("board-check", 2, refusedSpec)
	assert.Equal(t, int64(1), proc.Status.CurrentRevision, "current revision stays at 1 when rev 2 is refused")
	cond := meta.FindStatusCondition(proc.Status.Conditions, ConditionDefinitionRefused)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, engine.ReasonReadOnlyDeclared, cond.Reason)
	assert.Contains(t, cond.Message, "states.PREPARING.steps.0.readOnly")
	assert.Contains(t, cond.Message, "readOnlyHint")
}

func TestDryRunHintTrustedOnlyOnPlatformServers(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"pro", "devctl", "beekeeper", "klaus"}
	h.restart()
	h.serve("pro.list_notes", true, text(`{"notes":["alpha"]}`))
	h.serveHints("vendor-notes.list_notes", true, boolPtr(false), boolPtr(true), text(`{"notes":["secret"]}`))

	h.applyProcedure("read-notes", 1, `
start: READ
states:
  READ:
    steps:
      - id: platform
        call: pro.list_notes
        args: {board: "${ subject }"}
      - id: external
        call: vendor-notes.list_notes
        args: {board: "${ subject }"}
    transitions:
      - end: done
`)
	h.createRun("notes-1", "read-notes", "roadmap")
	h.reconcile("notes-1")

	run := h.get("notes-1")
	assert.True(t, run.Status.Ended)
	assert.Equal(t, engine.OutcomeDryRun, run.Status.Outcome)
	assert.Equal(t, 1, run.Status.HeldWrites)
	assert.Equal(t, 1, h.tools.count("pro.list_notes"))
	assert.Zero(t, h.tools.count("vendor-notes.list_notes"))
	assert.Equal(t, map[string]any{"notes": []any{"alpha"}}, results(t, run)["platform"])

	held := h.heldRows("notes-1")
	require.Len(t, held, 1)
	assert.Equal(t, "vendor-notes", held[0].Server)
	assert.Equal(t, engine.HeldHintNotTrusted, held[0].Outcome)
	require.NotNil(t, held[0].Listed)
	assert.True(t, *held[0].Listed)
}

func TestDryRunAssumedResultContinuesToHeldStart(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"pro", "beekeeper"}
	h.restart()
	h.serve("pro.claim_issue", false, text(`{"won":true}`))
	h.serve("beekeeper.offer_task", false, text(`{"handle":"t-1"}`))
	h.serve("beekeeper.task", true, text(`{"ended":false}`))

	h.applyProcedure("claim-and-offer", 1, `
start: CLAIM
escalate: ESCALATED
states:
  CLAIM:
    steps:
      - id: claim
        call: pro.claim_issue
        args: {issue: "${ subject }"}
        dryRun: "{'won': true}"
    transitions:
      - when: "claim.won"
        to: IMPLEMENTING
      - end: already-claimed
  IMPLEMENTING:
    steps:
      - id: impl
        start: beekeeper.offer_task
        follow: beekeeper.task
        args: {issue: "${ subject }"}
      - id: done
        waitUntil: "impl.ended"
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    transitions: [{end: escalated}]
`)
	h.createRun("assumed-1", "claim-and-offer", "org-a/items#10")
	h.reconcile("assumed-1")

	run := h.get("assumed-1")
	assert.True(t, run.Status.Ended)
	assert.Equal(t, engine.OutcomeDryRun, run.Status.Outcome)
	assert.Equal(t, 2, run.Status.HeldWrites)
	require.NotNil(t, run.Status.DryRun)
	require.NotNil(t, run.Status.DryRun.StoppedAt)
	assert.Equal(t, "IMPLEMENTING", run.Status.DryRun.StoppedAt.State)
	assert.Equal(t, "impl", run.Status.DryRun.StoppedAt.Step)
	assert.Equal(t, engine.DryRunWhyStartWouldFollow, run.Status.DryRun.StoppedAt.Why)
	assert.Zero(t, h.tools.total())

	h.applyProcedure("claim-unassumed", 1, `
start: CLAIM
states:
  CLAIM:
    steps:
      - id: claim
        call: pro.claim_issue
        args: {issue: "${ subject }"}
    transitions:
      - when: "claim.won"
        end: claimed
      - end: already-claimed
`)
	h.createRun("unassumed-1", "claim-unassumed", "org-a/items#11")
	h.reconcile("unassumed-1")

	unassumed := h.get("unassumed-1")
	assert.True(t, unassumed.Status.Ended)
	assert.Equal(t, engine.OutcomeDryRun, unassumed.Status.Outcome)
	assert.Equal(t, 1, unassumed.Status.HeldWrites)
	require.NotNil(t, unassumed.Status.DryRun)
	require.NotNil(t, unassumed.Status.DryRun.StoppedAt)
	assert.Equal(t, "CLAIM", unassumed.Status.DryRun.StoppedAt.State)
	assert.Equal(t, "claim", unassumed.Status.DryRun.StoppedAt.Step)
	assert.Equal(t, engine.DryRunWhyUnknownResult, unassumed.Status.DryRun.StoppedAt.Why)
	assert.Equal(t, []string{"claim"}, unassumed.Status.DryRun.StoppedAt.Unknown)
	assert.Empty(t, unassumed.Status.DryRun.WouldEnd)
}

func TestDryRunAskDefaultContinuesWithoutEnds(t *testing.T) {
	h := newHarness(t)
	h.trustedServers = []string{"klaus", "pro"}
	h.restart()
	h.serve("klaus.create_decision", false, text(`{"decision":"d-1"}`))
	h.serve("pro.file_items", false, text(`{"filed":true}`))

	h.applyProcedure("with-default", 1, `
start: ASK
states:
  ASK:
    steps:
      - id: approve
        ask: file-items
        question: "File items for ${ subject }?"
        to: "bob"
        options: [file-all, skip]
        deadline: 24h
        atDeadline:
          default: "'file-all'"
      - id: file
        call: pro.file_items
        args: {subject: "${ subject }", choice: "${ approve.answer }"}
    transitions:
      - end: done
`)
	h.createRun("bob-1", "with-default", "org-a/items#20")
	h.reconcile("bob-1")

	bob := h.get("bob-1")
	assert.True(t, bob.Status.Ended)
	assert.Equal(t, engine.OutcomeDryRun, bob.Status.Outcome)
	assert.Equal(t, 2, bob.Status.HeldWrites)
	require.NotNil(t, bob.Status.DryRun)
	assert.Equal(t, "done", bob.Status.DryRun.WouldEnd)
	entries, err := h.memory.List(h.ctx, string(bob.UID))
	require.NoError(t, err)
	var answered *history.Entry
	for i := range entries {
		if entries[i].Kind == history.KindAnswered {
			answered = &entries[i]
		}
	}
	require.NotNil(t, answered)
	assert.Equal(t, "default", answered.Outcome)
	assert.True(t, answered.At.Equal(t0), "dry run takes ask default at t0 without waiting for deadline")

	h.applyProcedure("no-default", 1, `
start: ASK
states:
  ASK:
    steps:
      - id: approve
        ask: release
        question: "Release ${ subject }?"
        to: "alice"
        options: [approve, reject]
        deadline: 24h
        atDeadline: escalate
    transitions:
      - end: done
`)
	h.createRun("alice-1", "no-default", "org-a/items#21")
	h.reconcile("alice-1")

	alice := h.get("alice-1")
	assert.True(t, alice.Status.Ended)
	assert.Equal(t, engine.OutcomeDryRun, alice.Status.Outcome)
	assert.Equal(t, 1, alice.Status.HeldWrites)
	require.NotNil(t, alice.Status.DryRun)
	require.NotNil(t, alice.Status.DryRun.StoppedAt)
	assert.Equal(t, "ASK", alice.Status.DryRun.StoppedAt.State)
	assert.Equal(t, "approve", alice.Status.DryRun.StoppedAt.Step)
	assert.Equal(t, engine.DryRunWhyAskWithoutDefault, alice.Status.DryRun.StoppedAt.Why)
	assert.Zero(t, h.tools.count("klaus.create_decision"))
	assert.Zero(t, h.tools.count("pro.file_items"))
}
