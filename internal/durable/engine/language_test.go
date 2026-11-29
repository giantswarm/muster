package engine

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/durable/call"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestDefinitionErrorsPointAtTheField(t *testing.T) {
	const base = "start: A\nstates:\n  A:\n    steps:\n      - "
	for _, tc := range []struct{ step, field, reason string }{
		{"{call: s.t, args: {nested: {value: '${ subjet }'}}}", "args.nested.value", "UndeclaredReference"},
		{"{call: s.t, if: \"size(subject) > '2'\"}", "if", "TypeError"},
		{"{call: s.t, forEach: unknown, as: item}", "forEach", "UndeclaredReference"},
		{"{call: s.t, forEach: '[1]'}", "as", "Invalid"},
		{"{call: s.t, as: item}", "as", "Invalid"},
		{"{call: s.t, classify: {oops: {when: 'true'}}}", "classify", "Invalid"},
		{"{call: s.t, classify: {bug: {when: unknown}}}", "classify.bug.when", "UndeclaredReference"},
		{"{call: s.t, classify: {refusal: {when: 'true', reason: unknown}}}", "classify.refusal.reason", "UndeclaredReference"},
		{"{call: s.t, timeout: forever}", "timeout", "Invalid"},
		{"{id: c, decide: choice, options: [ok], mode: rule, rule: unknown}", "rule", "UndeclaredReference"},
		{"{id: c, ask: person, question: q, options: [ok], deadline: 1d, atDeadline: default, default: wrong}", "default", "Invalid"},
		{"{id: c, run: child, subject: '${ typo }'}", "subject", "UndeclaredReference"},
	} {
		t.Run(tc.field+"/"+tc.reason, func(t *testing.T) {
			var spec v1.ProcedureSpec
			require.NoError(t, yaml.Unmarshal([]byte(base+tc.step), &spec))
			_, err := Compile("p", "uid", 1, spec)
			require.ErrorIs(t, err, ErrRefused)
			require.Contains(t, err.Error(), "states.A.steps.0."+tc.field)
			require.Equal(t, tc.reason, DefinitionReason(err))
			if tc.reason != "Invalid" {
				require.Contains(t, err.Error(), "column")
			}
		})
	}
}

func TestLetCycleAndScopedComprehensions(t *testing.T) {
	var spec v1.ProcedureSpec
	require.NoError(t, yaml.Unmarshal([]byte("start: A\nlet: {a: '${ b }', b: '${ a }'}\nstates: {A: {}}"), &spec))
	_, err := Compile("p", "uid", 1, spec)
	require.ErrorContains(t, err, "circular binding")
	rev := compile(t, 1, `
start: A
let: {items: [1, 2], count: "${ items.filter(items, items > 1).size() }"}
states: {A: {transitions: [{when: "count == 1", end: done}]}}
`)
	require.Equal(t, "done", Start(rev, Run{}, t0).Outcome)
}

func TestOrderedForEachCheckpointsEachElementAndGuard(t *testing.T) {
	rev := compile(t, 1, `
start: A
let: {numbers: [1, 2, 3]}
states:
  A:
    steps:
    - id: measured
      forEach: numbers
      as: number
      if: number != 2
      call: fixture.measure
      args: {"n": "${ number }"}
    transitions:
    - {when: "measured.size() == 3 && measured[1] == null && measured[2].n == 3", end: done}
`)
	run := Run{UID: "one"}
	run.Status = Start(rev, run, t0)
	first := next(t, rev, run)
	require.Equal(t, float64(1), first.Args["n"])
	require.Equal(t, first.Key, next(t, rev, run).Key)
	run.Status = ApplyCall(rev, run, first, ok(first.Args), t0)
	third := next(t, rev, run)
	require.Equal(t, float64(3), third.Args["n"])
	require.NotEqual(t, first.Key, third.Key)
	run.Status = ApplyCall(rev, run, third, ok(third.Args), t0)
	require.Equal(t, "done", run.Status.Outcome)
	require.Nil(t, run.Status.Iteration)
}

func TestExplicitExhaustionTargetAndResultClassifiers(t *testing.T) {
	rev := compile(t, 1, `
start: A
states:
  A:
    attempts: {max: 1, onExhausted: REVIEW}
    steps:
    - id: action
      call: fixture.work
      timeout: 1m
      classify:
        transient: {when: "result.verdict == 'later'"}
        bug: {when: "error.message.startsWith('bad')", reason: "error.message"}
    transitions: [{to: A}]
  REVIEW: {transitions: [{end: exhausted}]}
`)
	run := Run{UID: "one"}
	run.Status = Start(rev, run, t0)
	a := next(t, rev, run)
	class, _ := a.Classify(call.OK, map[string]any{"verdict": "later"}, "")
	require.Equal(t, call.Transient, class)
	class, reason := a.Classify(call.Transient, nil, "bad input")
	require.Equal(t, call.Bug, class)
	require.Equal(t, "bad input", reason)
	run.Status = ApplyCall(rev, run, a, ok(map[string]any{"verdict": "ok"}), t0)
	require.Equal(t, "exhausted", run.Status.Outcome)
	require.Contains(t, run.Status.Escalation.Reason, "1/1")
}

func TestGuardBecomingFalseReleasesTheCurrentWait(t *testing.T) {
	rev := compile(t, 1, `
start: A
observe: {issue: {tool: fixture.issue}}
states:
  A:
    steps:
    - {id: first, if: issue.open, waitUntil: "false", deadline: 1h, atDeadline: pass}
    - {id: second, waitUntil: "false", deadline: 1d, atDeadline: pass}
`)
	run := Run{UID: "guard"}
	run.Status = Start(rev, run, t0)
	reads, err := Sources(rev, run)
	require.NoError(t, err)
	require.Len(t, reads, 1)
	run.Status = SourceReading(rev, run, reads[0], map[string]any{"open": true}, t0)
	run.Status = SettleRun(rev, run, t0)
	require.Equal(t, "first", run.Status.Wait.On)
	run.Status = SourceReading(rev, run, reads[0], map[string]any{"open": false}, t0)
	run.Status = SettleRun(rev, run, t0)
	run.Status = SettleRun(rev, run, t0)
	require.Equal(t, "second", run.Status.Wait.On)
	require.Equal(t, t0.Add(24*time.Hour), run.Status.Wait.Deadline.Time)
}
