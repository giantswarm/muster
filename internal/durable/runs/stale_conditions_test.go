package runs

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A cancelled run no longer says it waits for a tool to be served, whether
// a step's tool or a source's held it.
func TestAnEndedRunDropsWhatItWaitedFor(t *testing.T) {
	for name, tc := range map[string]struct {
		spec, tool, cond string
	}{
		"step": {specA, "fixture.mark", ConditionBlocked},
		"source": {`
mode: live
start: WAITING
escalate: ESCALATED
observe:
  check:
    tool: fixture.check
    args: { subject: "${ subject }" }
states:
  WAITING:
    steps:
      - id: ready
        waitUntil: "check.status == 'done'"
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    transitions:
      - end: escalated
`, "fixture.check", ConditionSourceNotServed},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.applyProcedure("a", 1, tc.spec)
			h.tools.mu.Lock()
			delete(h.tools.readOnly, tc.tool)
			h.tools.mu.Unlock()
			h.createRun("r", "a", "fixture/1")
			h.reconcile("r")
			require.NotNil(t, condition(h.get("r").Status.Conditions, tc.cond))

			run := h.get("r")
			if run.Annotations == nil {
				run.Annotations = map[string]string{}
			}
			run.Annotations[CancelAnnotation] = "no longer needed"
			require.NoError(t, h.client.Update(h.ctx, run))
			h.reconcile("r")
			h.reconcile("r")
			run = h.get("r")
			require.True(t, run.Status.Ended)
			assert.Nil(t, condition(run.Status.Conditions, tc.cond), "an ended run waits for nothing")
		})
	}
}

// A run that leaves the step its unserved tool held, here through an
// always transition, no longer says that step is blocked.
func TestARunPastTheBlockedStepIsNotBlocked(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("p", 1, `
mode: live
start: A
escalate: ESCALATED
observe:
  issue:
    tool: fixture.check
    args: { subject: "${ subject }" }
always:
  - in: [A]
    when: "issue.status == 'moved'"
    to: B
states:
  A:
    steps:
      - call: fixture.mark
        args: { subject: "${ subject }" }
    transitions:
      - end: done
  B:
    steps:
      - id: ready
        waitUntil: "issue.status == 'done'"
        deadline: 1h
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    transitions:
      - end: escalated
`)
	h.tools.mu.Lock()
	delete(h.tools.readOnly, "fixture.mark")
	h.tools.mu.Unlock()
	h.createRun("r", "p", "fixture/1")
	h.reconcile("r")
	require.Equal(t, ReasonToolNotServed, condition(h.get("r").Status.Conditions, ConditionBlocked).Reason)

	h.tools.answer("fixture.check", text(`{"status":"moved"}`))
	h.clock.Step(2 * DefaultPollInterval)
	h.drain()
	h.reconcile("r")
	run := h.get("r")
	require.Equal(t, "B", run.Status.State)
	assert.Nil(t, condition(run.Status.Conditions, ConditionBlocked), "the run waits in B, not on A's tool")
}
