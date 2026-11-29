package runs

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
)

func notVisible(tool string) answerFunc {
	return func(int, map[string]any) (*mcp.CallToolResult, error) {
		return nil, api.NotVisible(fmt.Errorf("tool not found: x_%s", strings.Replace(tool, ".", "_", 1)))
	}
}

func TestARefusedFollowIsRecordedNotPolledAgain(t *testing.T) {
	h := newHarness(t)
	h.fixture("work", "followed-task")
	h.serve("pro.get_issue_details", true, text(`{"status":"Up Next"}`))
	h.serve("beekeeper.offer_task", false, text(`{"handle":"task-1"}`))
	h.serve("beekeeper.task", true, notVisible("beekeeper.task"))
	h.serve("beekeeper.cancel_task", false, text(`{"cancelled":true}`))
	h.createRun("work-1", "work", "fixture/item")
	h.reconcile("work-1")
	require.Equal(t, 1, h.tools.count("beekeeper.task"))

	refusals := h.get("work-1").Status.Refusals
	require.Len(t, refusals, 1, "the run records why it can't follow its task")
	assert.True(t, strings.HasPrefix(refusals[0].Slot, "follow/"), refusals[0].Slot)
	assert.Contains(t, refusals[0].Reason, "tool not found: x_beekeeper_task")

	for range 3 {
		h.clock.Step(10 * time.Minute)
		h.drain()
		h.reconcile("work-1")
	}
	assert.Equal(t, 1, h.tools.count("beekeeper.task"), "a refused follow is not read again")
	assert.Len(t, h.get("work-1").Status.Refusals, 1)
	assert.NotNil(t, h.get("work-1").Status.Wait.UnobservedSince, "the wait it serves can't be observed")

	for range 6 {
		h.clock.Step(time.Hour)
		h.drain()
		h.reconcile("work-1")
	}
	stalled := condition(h.get("work-1").Status.Conditions, engine.ConditionStalled)
	require.NotNil(t, stalled, "past its deadline the wait says it can't be observed, as with a failing follow")
	assert.Equal(t, engine.StallDeadlinePassed, stalled.Reason)
	assert.Equal(t, 1, h.tools.count("beekeeper.task"))
}

// specRefusedFollow follows its task and waits on it alone. It observes
// nothing shared, as followed-task does with its issue: that Observation's
// polls would wake the run.
const specRefusedFollow = `
mode: "live"
start: "IMPLEMENTING"
escalate: "ESCALATED"
states:
  IMPLEMENTING:
    steps:
      - id: "impl"
        start: "beekeeper.offer_task"
        args: { kind: "implement", subject: "${ subject }" }
        follow: "beekeeper.task"
        cancel: "beekeeper.cancel_task"
      - id: "finished"
        waitUntil: "impl.ended"
        deadline: "1m"
        atDeadline: "escalate"
    transitions:
      - when: "impl.outcome == 'succeeded'"
        end: "done"
  ESCALATED:
    transitions:
      - end: "escalated"
`

// The wait's only source is a refused follow, which sets no wake of its own:
// only the run's own wakes may reconcile it here, and they stall it.
func TestARefusedFollowStallsItsWaitOnItsOwnWakes(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("work", 1, specRefusedFollow)
	h.serve("beekeeper.offer_task", false, text(`{"handle":"task-1"}`))
	h.serve("beekeeper.task", true, notVisible("beekeeper.task"))
	h.serve("beekeeper.cancel_task", false, text(`{"cancelled":true}`))
	h.createRun("work-1", "work", "fixture/item")
	h.reconcile("work-1")
	require.Len(t, h.get("work-1").Status.Refusals, 1)
	require.NotNil(t, h.get("work-1").Status.Wait.UnobservedSince)
	require.Empty(t, h.observations(), "no shared read wakes the run")
	deadline := h.get("work-1").Status.Wait.Deadline.Time

	h.clock.SetTime(deadline.Add(time.Second))
	assert.Contains(t, h.drain(), "work-1", "the run is woken at its wait's deadline")
	assert.Nil(t, condition(h.get("work-1").Status.Conditions, engine.ConditionStalled), "within the grace it isn't stalled yet")

	h.clock.SetTime(deadline.Add(engine.DeadlineGrace + time.Second))
	assert.Contains(t, h.drain(), "work-1", "and again once past the grace")
	stalled := condition(h.get("work-1").Status.Conditions, engine.ConditionStalled)
	require.NotNil(t, stalled, "past its deadline and the grace the wait stalls without any other event")
	assert.Equal(t, engine.StallDeadlinePassed, stalled.Reason)
	assert.Equal(t, 1, h.tools.count("beekeeper.task"), "and the refused follow is still not read again")
}

func TestARefusedAnswerIsRecordedNotPolledAgain(t *testing.T) {
	h := newHarness(t)
	h.fixture("default", "file-actions")
	h.serve("klaus.create_decision", false, text(`{"decision":"d-1"}`))
	h.serve("klaus.decision", true, notVisible("klaus.decision"))
	h.createRun("weekly", "default", "meetings")
	h.reconcile("weekly")
	require.Equal(t, 1, h.tools.count("klaus.decision"))

	refusals := h.get("weekly").Status.Refusals
	require.Len(t, refusals, 1, "the run records why it can't read the answer")
	assert.Equal(t, "answer/confirm", refusals[0].Slot)
	assert.Equal(t, "confirm", refusals[0].Step)
	assert.Contains(t, refusals[0].Reason, "tool not found: x_klaus_decision")

	h.clock.Step(2 * time.Hour)
	h.drain()
	h.reconcile("weekly")
	assert.Equal(t, 1, h.tools.count("klaus.decision"), "a refused answer is not read again")
	assert.False(t, h.get("weekly").Status.Ended, "nor is the default taken for an answer it could not read")
}
