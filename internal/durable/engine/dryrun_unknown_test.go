package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An assumed result that reads what the run doesn't know yet, and didn't
// hold, leaves the step's result unknown: the held call is recorded once and
// never planned again, and the run stops where it needs that result.
func TestADryRunHoldsOnceWhenItsAssumptionIsUnknown(t *testing.T) {
	rev := compile(t, 1, `
start: A
states:
  A:
    steps:
      - {id: x, call: fixture.write, dryRun: "{'v': signals.approval}"}
      - {id: reader, call: fixture.other, args: {v: "${ string(x) }"}}
    transitions: [{end: done}]
`)
	run := Run{UID: "u-unknown-assumption", Subject: "s/1"}
	run.Status = Start(rev, run, t0)
	a := next(t, rev, run)
	require.Equal(t, "x", a.Step)
	run.Status = ApplyHeld(rev, run, a, HeldCall{Listed: true}, t0)
	assert.Equal(t, 1, run.Status.HeldWrites)
	if !run.Status.Ended {
		assert.NotEqual(t, "x", next(t, rev, run).Step, "the held call is not planned again")
	}
	require.True(t, run.Status.Ended, "%+v", run.Status)
	assert.Equal(t, 1, run.Status.HeldWrites)
	assert.Equal(t, OutcomeDryRun, run.Status.Outcome)
	require.NotNil(t, run.Status.DryRun)
	require.NotNil(t, run.Status.DryRun.StoppedAt)
	assert.Equal(t, "x", run.Status.DryRun.StoppedAt.Step, "the run stops at the step whose result it needs")
	assert.Equal(t, DryRunWhyUnknownResult, run.Status.DryRun.StoppedAt.Why)
	assert.Equal(t, []string{"x"}, run.Status.DryRun.StoppedAt.Unknown)
}
