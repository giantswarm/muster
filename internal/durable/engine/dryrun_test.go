package engine

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestStepReadOnlyIsRefused(t *testing.T) {
	for _, value := range []string{"true", "false"} {
		t.Run(value, func(t *testing.T) {
			src := "start: PREPARING\nstates:\n  PREPARING:\n    steps:\n      - id: work\n        call: fixture.mark\n        readOnly: " + value + "\n    transitions:\n      - end: done\n"
			var spec v1.ProcedureSpec
			require.NoError(t, yaml.Unmarshal([]byte(src), &spec))
			_, err := Compile("p", "uid-p", 2, spec)
			require.ErrorIs(t, err, ErrRefused)
			assert.Equal(t, ReasonReadOnlyDeclared, DefinitionReason(err))
			assert.Contains(t, err.Error(), "states.PREPARING.steps.0.readOnly")
			assert.Contains(t, err.Error(), "readOnlyHint")
		})
	}
}

func TestStepDryRunRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec string
		want string
	}{
		{
			name: "dryRun on start",
			spec: "start: A\nstates:\n  A:\n    steps:\n      - {id: t, start: fixture.begin, follow: fixture.read, dryRun: \"{'ok': true}\"}\n    transitions: [{end: done}]",
			want: "call steps only",
		},
		{
			name: "dryRun on ask",
			spec: "start: A\nstates:\n  A:\n    steps:\n      - {id: a, ask: decide, question: q, options: [yes], dryRun: \"{'answer': 'yes'}\"}\n    transitions: [{end: done}]",
			want: "call steps only",
		},
		{
			name: "invalid CEL in dryRun",
			spec: "start: A\nstates:\n  A:\n    steps:\n      - {id: c, call: fixture.mark, dryRun: '1 +'}\n    transitions: [{end: done}]",
			want: "dryRun",
		},
		{
			name: "irreversible ask with object atDeadline default",
			spec: "start: A\nstates:\n  A:\n    steps:\n      - {id: a, ask: decide, question: q, options: [yes], reversible: false, deadline: 1h, atDeadline: {default: \"'yes'\"}}\n    transitions: [{end: done}]",
			want: "irreversible",
		},
		{
			name: "waitUntil with dryRun",
			spec: "start: A\nstates:\n  A:\n    steps:\n      - {id: w, waitUntil: 'true', deadline: 1h, atDeadline: pass, dryRun: \"{'ok': true}\"}\n    transitions: [{end: done}]",
			want: "call steps only",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var spec v1.ProcedureSpec
			require.NoError(t, yaml.Unmarshal([]byte(tc.spec), &spec))
			_, err := Compile("p", "uid-p", 1, spec)
			require.ErrorIs(t, err, ErrRefused)
			assert.Contains(t, strings.ToLower(err.Error()), strings.ToLower(tc.want))
		})
	}
}

func TestDryRunAssumedResultAndUnassumedUnknown(t *testing.T) {
	t.Run("assumed result continues to held start", func(t *testing.T) {
		rev := compile(t, 1, `
start: WORK
states:
  WORK:
    steps:
      - id: claim
        call: fixture.claim
        args: {subject: "${ subject }"}
        dryRun: "{'won': true}"
      - id: impl
        start: fixture.offer
        follow: fixture.task
        args: {subject: "${ subject }"}
    transitions:
      - when: "claim.won"
        end: done
      - end: lost
`)
		run := Run{UID: "u-assumed", Subject: "s/1"}
		run.Status = Start(rev, run, t0)
		a := next(t, rev, run)
		assert.Equal(t, "claim", a.Step)
		assert.False(t, a.IsStart())
		run.Status = ApplyHeld(rev, run, a, HeldCall{Server: "fixture", Listed: true, Destructive: false, Idempotent: true, Reason: HeldNotReadOnly}, t0)
		assert.False(t, run.Status.Ended)
		assert.Equal(t, 1, run.Status.HeldWrites)

		a = next(t, rev, run)
		assert.Equal(t, "impl", a.Step)
		assert.True(t, a.IsStart())
		run.Status = ApplyHeld(rev, run, a, HeldCall{Server: "fixture", Listed: true, Destructive: true, Reason: HeldNotReadOnly}, t0)
		assert.True(t, run.Status.Ended)
		assert.Equal(t, OutcomeDryRun, run.Status.Outcome)
		assert.Equal(t, 2, run.Status.HeldWrites)
		require.NotNil(t, run.Status.DryRun)
		require.NotNil(t, run.Status.DryRun.StoppedAt)
		assert.Equal(t, "WORK", run.Status.DryRun.StoppedAt.State)
		assert.Equal(t, "impl", run.Status.DryRun.StoppedAt.Step)
		assert.Equal(t, DryRunWhyStartWouldFollow, run.Status.DryRun.StoppedAt.Why)
	})

	t.Run("unassumed write stops ordered transitions and propagates through let", func(t *testing.T) {
		rev := compile(t, 1, `
start: WORK
let:
  won: "${ claim.won }"
states:
  WORK:
    steps:
      - id: claim
        call: fixture.claim
        args: {subject: "${ subject }"}
    transitions:
      - when: "won"
        end: done
      - end: fallback
`)
		run := Run{UID: "u-unassumed", Subject: "s/1"}
		run.Status = Start(rev, run, t0)
		a := next(t, rev, run)
		run.Status = ApplyHeld(rev, run, a, HeldCall{Server: "fixture", Listed: true, Destructive: true, Reason: HeldNotReadOnly}, t0)
		assert.True(t, run.Status.Ended)
		assert.Equal(t, OutcomeDryRun, run.Status.Outcome)
		require.NotNil(t, run.Status.DryRun)
		require.NotNil(t, run.Status.DryRun.StoppedAt)
		assert.Equal(t, "WORK", run.Status.DryRun.StoppedAt.State)
		assert.Equal(t, "claim", run.Status.DryRun.StoppedAt.Step)
		assert.Equal(t, DryRunWhyUnknownResult, run.Status.DryRun.StoppedAt.Why)
		assert.Equal(t, []string{"claim"}, run.Status.DryRun.StoppedAt.Unknown)
		assert.Empty(t, run.Status.DryRun.WouldEnd, "the fallback transition must not fire when the first condition is unknown")
	})
}

func TestDryRunAskWithAndWithoutDefault(t *testing.T) {
	t.Run("atDeadline object default continues immediately in dryRun and at deadline in live", func(t *testing.T) {
		spec := `
start: ASK
states:
  ASK:
    steps:
      - id: approve
        ask: "Approve?"
        question: "Approve ${ subject }?"
        to: "bob"
        options: [file-all, skip]
        deadline: 1h
        atDeadline:
          default: "'file-all'"
      - id: act
        call: fixture.apply
        args: {choice: "${ approve.answer }"}
    transitions:
      - end: done
`
		dryRev := compile(t, 1, spec)
		dry := Run{UID: "u-ask-dry", Subject: "s/1"}
		dry.Status = Start(dryRev, dry, t0)
		a := next(t, dryRev, dry)
		assert.True(t, a.IsAsk())
		dry.Status = ApplyHeld(dryRev, dry, a, HeldCall{Server: "klaus", Listed: true, Destructive: false, Reason: HeldNotReadOnly}, t0)
		assert.False(t, dry.Status.Ended)
		assert.Equal(t, map[string]any{"answer": "file-all", "defaulted": true}, result(t, dry.Status, "approve"))

		a = next(t, dryRev, dry)
		assert.Equal(t, "act", a.Step)
		assert.Equal(t, "file-all", a.Args["choice"])
		dry.Status = ApplyHeld(dryRev, dry, a, HeldCall{Server: "fixture", Listed: true, Destructive: true, Reason: HeldNotReadOnly}, t0)
		assert.True(t, dry.Status.Ended)
		assert.Equal(t, OutcomeDryRun, dry.Status.Outcome)
		require.NotNil(t, dry.Status.DryRun)
		assert.Equal(t, "done", dry.Status.DryRun.WouldEnd)

		liveRev := compile(t, 1, "mode: live\n"+spec)
		live := Run{UID: "u-ask-live", Subject: "s/1"}
		live.Status = Start(liveRev, live, t0)
		a = next(t, liveRev, live)
		live.Status = ApplyCall(liveRev, live, a, ok(map[string]any{"decision": "d-1"}), t0)
		poll := next(t, liveRev, live)
		live.Status, _ = ApplyObservation(liveRev, live, poll, map[string]any{"state": "open"}, t0.Add(time.Hour))
		assert.Equal(t, map[string]any{"answer": "file-all", "defaulted": true}, result(t, live.Status, "approve"))
	})

	t.Run("ask without default ends dryRun", func(t *testing.T) {
		rev := compile(t, 1, `
start: ASK
states:
  ASK:
    steps:
      - id: approve
        ask: "Approve?"
        question: "Approve?"
        to: "alice"
        options: [approve, reject]
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
`)
		run := Run{UID: "u-ask-nodef", Subject: "s/1"}
		run.Status = Start(rev, run, t0)
		run.Status = ApplyHeld(rev, run, next(t, rev, run), HeldCall{Server: "klaus", Listed: true, Reason: HeldNotReadOnly}, t0)
		assert.True(t, run.Status.Ended)
		assert.Equal(t, OutcomeDryRun, run.Status.Outcome)
		require.NotNil(t, run.Status.DryRun)
		require.NotNil(t, run.Status.DryRun.StoppedAt)
		assert.Equal(t, "ASK", run.Status.DryRun.StoppedAt.State)
		assert.Equal(t, "approve", run.Status.DryRun.StoppedAt.Step)
		assert.Equal(t, DryRunWhyAskWithoutDefault, run.Status.DryRun.StoppedAt.Why)
	})
}

func TestStartWithoutCancelLeavesTaskToFinish(t *testing.T) {
	rev := compile(t, 1, `
mode: live
start: WORK
escalate: ESCALATED
states:
  WORK:
    steps:
      - id: task
        start: fixture.begin
        follow: fixture.read
        args: {subject: "${ subject }"}
      - id: done
        waitUntil: "task.ended"
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    transitions: [{end: escalated}]
`)
	run := Run{UID: "u-nocancel", Subject: "s/1"}
	run.Status = Start(rev, run, t0)
	// First verify a frozen start without cancel is dropped if cancelled before reply.
	frozenRun := run
	frozenRun.Status = Cancel(rev, frozenRun, "withdrawn", t0)
	frozenRun.Status = SettleRun(rev, frozenRun, t0)
	assert.True(t, frozenRun.Status.Ended)
	assert.Equal(t, "cancelled", frozenRun.Status.Outcome)

	// Now start the task and cancel while it runs: it must be recorded in LeftToFinish.
	a := next(t, rev, run)
	run.Status = ApplyCall(rev, run, a, ok(map[string]any{"handle": "task-99"}), t0)
	require.Contains(t, run.Status.Tasks, "task")
	run.Status = Cancel(rev, run, "withdrawn", t0)
	require.NotNil(t, run.Status.Leaving)
	assert.Equal(t, []string{"task-99"}, run.Status.Leaving.LeftToFinish)
	lastRow := run.Status.PendingHistory[len(run.Status.PendingHistory)-1]
	assert.Equal(t, "leaving", lastRow.Kind)
	assert.Equal(t, map[string]any{"leftToFinish": []any{"task-99"}}, decodeResults(lastRow.Arguments))
	run.Status = SettleRun(rev, run, t0)
	assert.True(t, run.Status.Ended)
	assert.Equal(t, "cancelled", run.Status.Outcome)
	assert.Empty(t, run.Status.Tasks)
}

func TestDryRunEndWithZeroHeldWritesKeepsOutcome(t *testing.T) {
	rev := compile(t, 1, `
start: CHECK
states:
  CHECK:
    transitions:
      - end: withdrawn
`)
	run := Run{UID: "u-zero", Subject: "s/1"}
	run.Status = Start(rev, run, t0)
	assert.True(t, run.Status.Ended)
	assert.Equal(t, v1.ProcedureModeDryRun, run.Status.Mode)
	assert.Equal(t, "withdrawn", run.Status.Outcome)
	assert.Zero(t, run.Status.HeldWrites)
	assert.Nil(t, run.Status.DryRun)
}

func TestHeldObservationVersionsIncludesTransitiveSources(t *testing.T) {
	rev := compile(t, 1, `
start: CHECK
observe:
  issue:
    tool: fixture.issue
    args: {subject: "${ subject }"}
let:
  label: "${ issue.size }"
states:
  CHECK:
    steps:
      - id: note
        call: fixture.read
        args: {size: "${ label }"}
      - id: write
        call: fixture.update
        args: {note: "${ note.text }"}
    transitions:
      - end: done
`)
	run := Run{UID: "u-obs", Subject: "s/1"}
	run.Status = Start(rev, run, t0)
	srcs, err := Sources(rev, run)
	require.NoError(t, err)
	require.Len(t, srcs, 1)
	run.Status = SourceReading(rev, run, srcs[0], map[string]any{"size": "Small"}, t0)
	readAction := next(t, rev, run)
	run.Status = ApplyCall(rev, run, readAction, ok(map[string]any{"text": "sized"}), t0)
	writeAction := next(t, rev, run)
	run.Status = ApplyHeld(rev, run, writeAction, HeldCall{Server: "fixture", Listed: true, Destructive: true, Reason: HeldNotReadOnly}, t0)

	entries := HistoryEntries(run.UID, "org-a", "r1", "p", run.Status)
	var heldEntry *history.Entry
	for i := range entries {
		if entries[i].Kind == history.KindHeld {
			heldEntry = &entries[i]
		}
	}
	require.NotNil(t, heldEntry)
	assert.Equal(t, "fixture", heldEntry.Server)
	require.NotNil(t, heldEntry.Listed)
	assert.True(t, *heldEntry.Listed)
	require.NotNil(t, heldEntry.Destructive)
	assert.True(t, *heldEntry.Destructive)
	require.NotNil(t, heldEntry.Idempotent)
	assert.False(t, *heldEntry.Idempotent)
	var versions map[string]string
	require.NoError(t, json.Unmarshal(heldEntry.ObservationVersions, &versions))
	assert.NotEmpty(t, versions["issue"], "observation read through let and prior step is digested on the held row")
}

func TestDryRunChildStopsParentAtRunStep(t *testing.T) {
	rev := compile(t, 1, `
mode: live
start: CHANGES
escalate: ESCALATED
states:
  CHANGES:
    steps:
      - id: changes
        run: child
        subject: "${ subject }/1"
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
`)
	run := Run{UID: "u-parent", Subject: "s/1"}
	run.Status = Start(rev, run, t0)
	a := next(t, rev, run)
	require.Equal(t, Child, a.Kind)
	run.Status = ChildCreated(rev, run, a, "change-s-1-1-1", t0)
	run.Status = ChildViews(rev, run, "changes", []any{
		map[string]any{"name": "change-s-1-1-1", "subject": "s/1/1", "state": "WORK", "ended": true, "outcome": OutcomeDryRun},
	}, t0)
	run.Status = SettleRun(rev, run, t0)
	assert.True(t, run.Status.Ended)
	assert.Equal(t, v1.ProcedureModeLive, run.Status.Mode)
	assert.Equal(t, OutcomeDryRun, run.Status.Outcome)
	require.NotNil(t, run.Status.DryRun)
	require.NotNil(t, run.Status.DryRun.StoppedAt)
	assert.Equal(t, "CHANGES", run.Status.DryRun.StoppedAt.State)
	assert.Equal(t, "changes", run.Status.DryRun.StoppedAt.Step)
	assert.Equal(t, DryRunWhyUnknownResult, run.Status.DryRun.StoppedAt.Why)
}
