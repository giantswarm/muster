package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
)

func TestDryRunEdgeCases(t *testing.T) {
	t.Run("held onCancel call during leaving settles and completes cancellation", func(t *testing.T) {
		rev := compile(t, 1, `
start: WAIT
onCancel:
  - call: fixture.cleanup
    args: {subject: "${ subject }"}
states:
  WAIT:
    steps: [{id: w, waitUntil: "false", deadline: 1h, atDeadline: pass}]
    transitions: [{end: done}]
`)
		run := Run{UID: "u-cancel-dry", Subject: "s/1"}
		run.Status = Start(rev, run, t0)
		run.Status = Cancel(rev, run, "stopped", t0)
		a := next(t, rev, run)
		// Empty HeldCall exercises default server extraction and default not-read-only reason.
		run.Status = ApplyHeld(rev, run, a, HeldCall{Listed: true}, t0)
		assert.True(t, run.Status.Ended)
		assert.Equal(t, "cancelled", run.Status.Outcome)
		assert.Equal(t, 1, run.Status.HeldWrites)
	})

	t.Run("dryRun expression errors set Bug and unknown references stop dryRun", func(t *testing.T) {
		bugRev := compile(t, 1, `
start: A
states:
  A:
    steps:
      - id: x
        call: fixture.write
        dryRun: "subject.missing"
    transitions: [{end: done}]
`)
		bugRun := Run{UID: "u-bug", Subject: "s/1"}
		bugRun.Status = Start(bugRev, bugRun, t0)
		bugRun.Status = ApplyHeld(bugRev, bugRun, next(t, bugRev, bugRun), HeldCall{Listed: true}, t0)
		assert.True(t, meta.IsStatusConditionTrue(bugRun.Status.Conditions, "Bug"))

		unkRev := compile(t, 1, `
start: A
states:
  A:
    steps:
      - id: first
        call: fixture.one
      - id: second
        call: fixture.two
        dryRun: "{'v': first.val}"
    transitions: [{end: done}]
`)
		unkRun := Run{UID: "u-unk", Subject: "s/1"}
		unkRun.Status = Start(unkRev, unkRun, t0)
		unkRun.Status = ApplyHeld(unkRev, unkRun, next(t, unkRev, unkRun), HeldCall{Listed: true}, t0)
		unkRun.Status = ApplyHeld(unkRev, unkRun, next(t, unkRev, unkRun), HeldCall{Listed: true}, t0)
		assert.True(t, unkRun.Status.Ended)
		require.NotNil(t, unkRun.Status.DryRun)
		require.NotNil(t, unkRun.Status.DryRun.StoppedAt)
		assert.Equal(t, "first", unkRun.Status.DryRun.StoppedAt.Step)
		assert.Equal(t, DryRunWhyUnknownResult, unkRun.Status.DryRun.StoppedAt.Why)
	})

	t.Run("ask default variations in dryRun", func(t *testing.T) {
		plainRev := compile(t, 1, `
start: ASK
states:
  ASK:
    steps:
      - id: q
        ask: decide
        question: "Proceed?"
        to: "bob"
        options: [yes, no]
        default: yes
        deadline: 1h
        atDeadline: default
    transitions: [{end: done}]
`)
		plain := Run{UID: "u-plain", Subject: "s/1"}
		plain.Status = Start(plainRev, plain, t0)
		plain.Status = ApplyHeld(plainRev, plain, next(t, plainRev, plain), HeldCall{Listed: true}, t0)
		assert.True(t, plain.Status.Ended)
		assert.Equal(t, "done", plain.Status.DryRun.WouldEnd)

		badChoiceRev := compile(t, 1, `
start: ASK
states:
  ASK:
    steps:
      - id: q
        ask: decide
        question: "Proceed?"
        to: "bob"
        options: [yes, no]
        deadline: 1h
        atDeadline: {default: "subject"}
    transitions: [{end: done}]
`)
		bad := Run{UID: "u-bad", Subject: "bogus"}
		bad.Status = Start(badChoiceRev, bad, t0)
		bad.Status = ApplyHeld(badChoiceRev, bad, next(t, badChoiceRev, bad), HeldCall{Listed: true}, t0)
		assert.True(t, meta.IsStatusConditionTrue(bad.Status.Conditions, "Bug"))

		unkDefaultRev := compile(t, 1, `
start: ASK
states:
  ASK:
    steps:
      - id: prior
        call: fixture.one
      - id: q
        ask: decide
        question: "Proceed?"
        to: "bob"
        options: [yes, no]
        deadline: 1h
        atDeadline: {default: "prior.choice"}
    transitions: [{end: done}]
`)
		unk := Run{UID: "u-unk-def", Subject: "s/1"}
		unk.Status = Start(unkDefaultRev, unk, t0)
		unk.Status = ApplyHeld(unkDefaultRev, unk, next(t, unkDefaultRev, unk), HeldCall{Listed: true}, t0)
		assert.True(t, unk.Status.Ended)
		require.NotNil(t, unk.Status.DryRun)
		require.NotNil(t, unk.Status.DryRun.StoppedAt)
		assert.Equal(t, "prior", unk.Status.DryRun.StoppedAt.Step)
		assert.Equal(t, DryRunWhyUnknownResult, unk.Status.DryRun.StoppedAt.Why)
	})
}
