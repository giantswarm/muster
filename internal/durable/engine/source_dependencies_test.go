package engine

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestStateAndWaitReadDependencies(t *testing.T) {
	rev := compile(t, 1, `
start: A
observe:
  board: {tool: s.board}
  issue: {tool: s.issue, args: {id: "${ board.id }"}}
  mail: {tool: s.mail}
  fallback: {tool: s.default}
let:
  ready: "${ issue.ready && job.ended }"
always:
- {in: [B], when: "mail.closed", end: closed}
onCancel:
- {call: s.close, args: {id: "${ mail.id }"}}
states:
  A:
    steps:
    - {id: job, start: s.start, follow: s.follow, cancel: s.stop}
    - waitUntil: {done: ready, reviewed: issue.approved}
      deadline: "${ '3m' }"
      atDeadline: {default: fallback.answer}
    transitions: [{to: B}]
  B:
    transitions: [{end: done}]
`)
	run := Run{}
	run.Status = Start(rev, run, t0)
	require.Equal(t, []string{"board", "fallback", "issue"}, rev.states["A"].sources)
	require.Equal(t, []string{"mail"}, rev.states["B"].sources)
	run.Status.Step = 1
	run.Status.Tasks = map[string]v1.ProcedureTask{"job": {ResultID: "job", Follow: "s.follow", Handle: "task"}}
	run.Status.Wait = &v1.ProcedureRunWait{On: "states.A.steps.1"}
	byCondition, defaults := WaitDependencies(rev, run)
	require.Equal(t, []string{"board", "issue", "job"}, byCondition["done"])
	require.Equal(t, []string{"board", "issue"}, byCondition["reviewed"])
	require.Equal(t, []string{"fallback"}, defaults)
	actions, err := Sources(rev, run)
	require.NoError(t, err)
	require.Len(t, actions, 3, "issue's arguments are unknown until board answers")
	run.Status.Leaving = &v1.ProcedureExit{}
	actions, err = Sources(rev, run)
	require.NoError(t, err)
	require.Empty(t, actions)
	run.Status.CancelReason = "withdrawn"
	actions, err = Sources(rev, run)
	require.NoError(t, err)
	require.Len(t, actions, 1)
	require.Equal(t, "s.mail", actions[0].Tool)
}

func TestAnonymousWaitRepeatsItsEvaluatedDeadline(t *testing.T) {
	rev := compile(t, 1, `
start: WAITING
states:
  WAITING:
    steps: [{waitUntil: 'false', deadline: "${ '2m' }", atDeadline: re-observe}]
    transitions: [{end: done}]
`)
	run := Run{}
	run.Status = Start(rev, run, t0)
	run.Status = SettleRun(rev, run, t0)
	for i := 1; i <= 3; i++ {
		due := t0.Add(time.Duration(i) * 2 * time.Minute)
		require.Equal(t, due, run.Status.Wait.Deadline.Time)
		run.Status = SharedDeadline(rev, run, due)
		row := run.Status.PendingHistory[len(run.Status.PendingHistory)-1]
		require.Equal(t, "states.WAITING.steps.0", row.Step)
		require.Equal(t, "deadline", row.Outcome)
	}
	run.Status.Wait.Deadline = metav1.NewTime(t0)
	run.Status.Wait.Period = "invalid"
	run.Status = SharedDeadline(rev, run, t0)
	require.NotEmpty(t, run.Status.Conditions)
}
