package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/durable/call"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

var t0 = time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)

// specA calls two tools in STARTING, then waits on the task's check.
const specA = `
mode: live
start: STARTING
escalate: ESCALATED
states:
  STARTING:
    steps:
      - call: fixture.mark
        args: { subject: "${ subject }" }
      - id: task
        call: fixture.start
        args: { subject: "${ subject }" }
    transitions:
      - to: WAITING
  WAITING:
    steps:
      - id: check
        waitUntil: "check.status == 'done'"
        observe: fixture.check
        args: { handle: "${ task.handle }" }
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    transitions:
      - end: escalated
`

// specC waits on the subject's check and writes a notice when it escalates.
const specC = `
mode: live
start: WAITING
escalate: ESCALATED
states:
  WAITING:
    steps:
      - id: check
        waitUntil: "check.status == 'done'"
        observe: fixture.check
        args: { subject: "${ subject }" }
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    steps:
      - call: fixture.notify
        args: { subject: "${ subject }", text: "${ run.escalation.reason }" }
    transitions:
      - end: escalated
`

func compile(t *testing.T, generation int64, src string) *Revision {
	t.Helper()
	var spec musterv1alpha1.ProcedureSpec
	require.NoError(t, yaml.Unmarshal([]byte(src), &spec))
	rev, err := Compile("p", "uid-p", generation, spec)
	require.NoError(t, err)
	return rev
}

func kinds(st musterv1alpha1.ProcedureRunStatus) string {
	var out []string
	for _, e := range st.PendingHistory {
		out = append(out, fmt.Sprintf("%s:%s:%s", e.Kind, e.State, e.Step))
	}
	return strings.Join(out, ",")
}

func result(t *testing.T, st musterv1alpha1.ProcedureRunStatus, id string) any {
	t.Helper()
	return decodeResults(st.Results)[id]
}

func next(t *testing.T, rev *Revision, run Run) Action {
	t.Helper()
	a, err := Next(rev, run)
	require.NoError(t, err)
	return a
}

func ok(answer map[string]any) CallOutcome {
	return CallOutcome{Class: call.OK, Answer: answer, Principal: "client:org-a"}
}

func TestARunCallsInOrderWaitsAndEnds(t *testing.T) {
	rev := compile(t, 1, specA)
	run := Run{UID: "uid-1", Subject: "fixture/1"}
	run.Status = Start(rev, run, t0)
	assert.Equal(t, "STARTING", run.Status.State)
	assert.Equal(t, int64(1), run.Status.Revision.Generation)
	assert.Equal(t, musterv1alpha1.ProcedureModeLive, run.Status.Mode)

	mark := next(t, rev, run)
	assert.Equal(t, Call, mark.Kind)
	assert.Equal(t, "fixture.mark", mark.Tool)
	assert.Equal(t, "uid-1/STARTING/1/#1", mark.Key)
	assert.Equal(t, map[string]any{"subject": "fixture/1"}, mark.Args)
	run.Status = ApplyCall(rev, run, mark, ok(map[string]any{"marked": true}), t0)

	start := next(t, rev, run)
	assert.Equal(t, "uid-1/STARTING/1/task", start.Key)
	run.Status = ApplyCall(rev, run, start, ok(map[string]any{"handle": "task-1"}), t0)

	assert.Equal(t, "WAITING", run.Status.State)
	require.NotNil(t, run.Status.Wait)
	assert.Equal(t, "check", run.Status.Wait.On)
	assert.Equal(t, t0, run.Status.Wait.Since.Time)
	assert.Equal(t, t0.Add(time.Hour), run.Status.Wait.Deadline.Time)
	assert.Equal(t, "escalate", run.Status.Wait.AtDeadline)
	assert.Equal(t, map[string]any{"handle": "task-1"}, result(t, run.Status, "task"))

	check := next(t, rev, run)
	assert.Equal(t, Observe, check.Kind)
	assert.Equal(t, map[string]any{"handle": "task-1"}, check.Args)
	assert.Equal(t, t0.Add(time.Hour), check.Deadline)

	var changed bool
	run.Status, changed = ApplyObservation(rev, run, check, map[string]any{"status": "running"}, t0)
	assert.True(t, changed, "the first answer is a change")
	_, changed = ApplyObservation(rev, run, check, map[string]any{"status": "running"}, t0.Add(time.Minute))
	assert.False(t, changed, "an unchanged answer changes nothing")

	run.Status, changed = ApplyObservation(rev, run, check, map[string]any{"status": "done"}, t0.Add(10*time.Minute))
	assert.True(t, changed)
	assert.True(t, run.Status.Ended)
	assert.Equal(t, "done", run.Status.Outcome)
	assert.Equal(t, []string{"STARTING", "WAITING"}, run.Status.Visited)
	assert.Equal(t, "entered:STARTING:,called:STARTING:#1,called:STARTING:task,entered:WAITING:,"+
		"observed:WAITING:check,observed:WAITING:check,ended:WAITING:", kinds(run.Status))
	for i, e := range run.Status.PendingHistory {
		assert.Equal(t, int64(i+1), e.Seq)
	}
	called := run.Status.PendingHistory[2]
	assert.Equal(t, "fixture.start", called.Tool)
	assert.Equal(t, "uid-1/STARTING/1/task", called.IdempotencyKey)
	assert.Equal(t, "client:org-a", called.Principal)
	assert.Equal(t, "ok", called.Outcome)
	assert.Equal(t, None, next(t, rev, run).Kind)
}

func TestADeadlineReobservesThenEscalatesWithItsReason(t *testing.T) {
	rev := compile(t, 1, specC)
	run := Run{UID: "uid-s", Subject: "fixture/stuck"}
	run.Status = Start(rev, run, t0)
	check := next(t, rev, run)
	run.Status, _ = ApplyObservation(rev, run, check, map[string]any{"status": "running"}, t0)

	deadline := t0.Add(time.Hour)
	run.Status, _ = ApplyObservation(rev, run, check, map[string]any{"status": "running"}, deadline)
	assert.Equal(t, "ESCALATED", run.Status.State)
	require.NotNil(t, run.Status.Escalation)
	assert.Equal(t, "WAITING", run.Status.Escalation.From)
	assert.Contains(t, run.Status.Escalation.Reason, "deadline 2026-11-23T10:00:00Z")
	assert.Contains(t, run.Status.Escalation.Reason, "re-observed")

	notify := next(t, rev, run)
	assert.Equal(t, "fixture.notify", notify.Tool)
	assert.Equal(t, run.Status.Escalation.Reason, notify.Args["text"])
	run.Status = ApplyCall(rev, run, notify, ok(map[string]any{"posted": true}), deadline)
	assert.True(t, run.Status.Ended)
	assert.Equal(t, "escalated", run.Status.Outcome)
	assert.Equal(t, []string{"WAITING", "ESCALATED"}, run.Status.Visited)
}

func TestAConditionThatHoldsAtTheDeadlineEndsNormally(t *testing.T) {
	rev := compile(t, 1, specC)
	run := Run{UID: "uid-l", Subject: "fixture/late"}
	run.Status = Start(rev, run, t0)
	check := next(t, rev, run)
	run.Status, _ = ApplyObservation(rev, run, check, map[string]any{"status": "done"}, t0.Add(time.Hour))
	assert.Equal(t, "done", run.Status.Outcome)
	assert.Equal(t, []string{"WAITING"}, run.Status.Visited)
}

func TestRefusalsHoldAndTransientFailuresChangeNothing(t *testing.T) {
	rev := compile(t, 1, specA)
	run := Run{UID: "uid-1", Subject: "fixture/1"}
	run.Status = Start(rev, run, t0)
	mark := next(t, rev, run)

	same := ApplyCall(rev, run, mark, CallOutcome{Class: call.Transient, Message: "503"}, t0)
	assert.Equal(t, run.Status, same)

	refused := ApplyCall(rev, run, mark, CallOutcome{Class: call.Refusal, Message: "not allowed"}, t0)
	assert.Equal(t, "STARTING", refused.State)
	require.Len(t, refused.Refusals, 1)
	assert.Equal(t, "not allowed", refused.Refusals[0].Reason)
	run.Status = refused
	assert.Equal(t, None, next(t, rev, run).Kind)
	assert.Equal(t, "refusal", refused.PendingHistory[1].Outcome)
}

func TestADryRunStopsAtItsFirstHeldCall(t *testing.T) {
	rev := compile(t, 1, strings.Replace(specA, "mode: live", "mode: dryRun", 1))
	run := Run{UID: "uid-d", Subject: "fixture/1"}
	run.Status = Start(rev, run, t0)
	assert.Equal(t, musterv1alpha1.ProcedureModeDryRun, run.Status.Mode)
	held := HeldCall{Server: "fixture", Listed: true, Destructive: true, Reason: HeldNotReadOnly}
	run.Status = ApplyHeld(rev, run, next(t, rev, run), held, t0)
	assert.False(t, run.Status.Ended, "an unused held step lets the dry run continue")
	assert.Equal(t, 1, run.Status.HeldWrites)
	run.Status = ApplyHeld(rev, run, next(t, rev, run), held, t0)
	assert.True(t, run.Status.Ended, "reading the unassumed task result ends the dry run")
	assert.Equal(t, OutcomeDryRun, run.Status.Outcome)
	assert.Equal(t, 2, run.Status.HeldWrites)
	require.NotNil(t, run.Status.DryRun)
	require.NotNil(t, run.Status.DryRun.StoppedAt)
	assert.Equal(t, "STARTING", run.Status.DryRun.StoppedAt.State)
	assert.Equal(t, "task", run.Status.DryRun.StoppedAt.Step)
	assert.Equal(t, DryRunWhyUnknownResult, run.Status.DryRun.StoppedAt.Why)
	assert.Equal(t, []string{"task"}, run.Status.DryRun.StoppedAt.Unknown)
	assert.Equal(t, "entered:STARTING:,held:STARTING:#1,held:STARTING:task,entered:WAITING:,ended:WAITING:", kinds(run.Status))
}

func TestTheModeDefaultsToDryRun(t *testing.T) {
	rev := compile(t, 1, strings.Replace(specA, "mode: live\n", "", 1))
	assert.Equal(t, musterv1alpha1.ProcedureModeDryRun, Start(rev, Run{UID: "u"}, t0).Mode)
}

func TestTransitionsWithConditionsAndNoneThatHolds(t *testing.T) {
	rev := compile(t, 1, `
start: A
escalate: E
states:
  A:
    steps:
      - id: probe
        call: fixture.probe
    transitions:
      - when: "probe.n > 1"
        to: B
      - when: "probe.n == 1"
        end: one
  B:
    transitions:
      - end: many
  E:
    transitions:
      - end: escalated
`)
	for answer, want := range map[float64]string{2: "many", 1: "one", 0: "escalated"} {
		run := Run{UID: "u"}
		run.Status = Start(rev, run, t0)
		st := ApplyCall(rev, run, next(t, rev, run), ok(map[string]any{"n": answer}), t0)
		assert.Equal(t, want, st.Outcome, "probe.n = %v", answer)
	}
}

func TestStatesThatLoopWithoutStepsBlock(t *testing.T) {
	rev := compile(t, 1, `
start: A
states:
  A: { transitions: [ { to: B } ] }
  B: { transitions: [ { to: A } ] }
`)
	st := Start(rev, Run{UID: "u"}, t0)
	assert.True(t, st.Ended)
	assert.Equal(t, "blocked", st.Outcome)
	assert.Contains(t, st.Escalation.Reason, "transitions without a step")
}

func TestNextRefusesAStateTheRevisionLacks(t *testing.T) {
	rev := compile(t, 1, specC)
	_, err := Next(rev, Run{Status: musterv1alpha1.ProcedureRunStatus{State: "GONE"}})
	assert.ErrorContains(t, err, `no state "GONE"`)
}

func TestHistoryEntriesCarryTheRun(t *testing.T) {
	rev := compile(t, 3, specC)
	st := Start(rev, Run{UID: "uid-h", Subject: "s"}, t0)
	entries := HistoryEntries("uid-h", "org-a", "run-1", "p", st)
	require.Len(t, entries, 1)
	e := entries[0]
	assert.Equal(t, "uid-h", e.RunUID)
	assert.Equal(t, int64(1), e.Seq)
	assert.Equal(t, "3", e.Revision)
	assert.Equal(t, "live", e.Mode)
	assert.Equal(t, "entered", string(e.Kind))
	assert.Equal(t, "WAITING", e.State)
	assert.Equal(t, t0, e.At)
	assert.Equal(t, "run-1", e.Run)
}
