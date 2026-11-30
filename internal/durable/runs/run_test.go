package runs

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestARunCallsOnceWaitsAndResumesAfterARestart(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.createRun("a-1", "a", "fixture/1")

	assert.Equal(t, RequeueNone, h.reconcile("a-1"))
	assert.Equal(t, 1, h.tools.count("fixture.mark"))
	assert.Equal(t, 1, h.tools.count("fixture.start"))
	assert.Equal(t, 1, h.tools.count("fixture.check"), "the wait is polled when it begins")
	assert.Equal(t, "uid-a-1/STARTING/1/task", h.tools.requests("fixture.start")[0].key)
	assert.Nil(t, h.tools.requests("fixture.check")[0].key, "an observation carries no key")

	run := h.get("a-1")
	assert.Contains(t, run.Finalizers, Finalizer)
	assert.Equal(t, "WAITING", run.Status.State)
	assert.Equal(t, map[string]any{"handle": "task-1"}, results(t, run)["task"])
	wait := run.Status.Wait
	require.NotNil(t, wait)
	assert.Equal(t, "check", wait.On)
	assert.Equal(t, t0, wait.Since.UTC())
	assert.Equal(t, t0.Add(time.Hour), wait.Deadline.UTC())
	assert.Equal(t, "escalate", wait.AtDeadline)
	assert.Equal(t, "entered:STARTING:,called:STARTING:#1,called:STARTING:task,entered:WAITING:,observed:WAITING:check", h.rows("a-1"))
	entries, err := h.memory.List(h.ctx, "uid-a-1")
	require.NoError(t, err)
	assert.Equal(t, "muster", entries[2].Principal)
	assert.Equal(t, "uid-a-1/STARTING/1/task", entries[2].IdempotencyKey)
	assert.Equal(t, "1", entries[2].Revision)
	assert.Equal(t, 1, h.trackedCount(TrackProcedure))
	assert.Positive(t, h.trackedCount(TrackRun))

	h.restart()
	assert.Equal(t, RequeueNone, h.reconcile("a-1"))
	assert.Equal(t, 1, h.tools.count("fixture.mark"), "a recorded call is never made again")
	assert.Equal(t, 1, h.tools.count("fixture.start"))
	assert.Equal(t, 2, h.tools.count("fixture.check"), "a wait new to this process is polled at once")
	after := h.get("a-1")
	assert.Equal(t, wait, after.Status.Wait, "the wait goes on unchanged")
	assert.Equal(t, run.ResourceVersion, after.ResourceVersion)
}

func TestAnIdleWaitWritesNothing(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.createRun("idle", "a", "fixture/idle")
	h.reconcile("idle")
	rv, rows := h.get("idle").ResourceVersion, h.rows("idle")

	for range 30 {
		h.clock.Step(time.Minute)
		require.Equal(t, []string{"idle"}, h.drain(), "the run wakes for its next poll")
	}
	assert.Equal(t, 31, h.tools.count("fixture.check"))
	assert.Equal(t, rv, h.get("idle").ResourceVersion, "30 unchanged polls leave the object as it was")
	assert.Equal(t, rows, h.rows("idle"), "an unchanged observation records nothing")
}

func TestADeadlineIsReobservedThenEscalatesOnce(t *testing.T) {
	h := newHarness(t)
	h.c.cfg.MaxPollInterval = time.Hour
	h.applyProcedure("c", 1, specC)
	h.tools.answer("fixture.check", func(_ int, args map[string]any) (*mcp.CallToolResult, error) {
		status := "running"
		if args["subject"] == "fixture/late" && !h.clock.Now().Before(t0.Add(time.Hour)) {
			status = "done"
		}
		res := mcp.NewToolResultText(`{"status":"` + status + `"}`)
		res.Meta = mcp.NewMetaFromMap(map[string]any{MetaNextPollMs: float64(30 * time.Minute / time.Millisecond)})
		return res, nil
	})
	h.createRun("stuck", "c", "fixture/stuck")
	h.createRun("late", "c", "fixture/late")
	h.reconcile("stuck")
	h.reconcile("late")

	h.clock.Step(29 * time.Minute)
	assert.Empty(t, h.drain(), "nothing is due before nextPollMs")
	h.clock.Step(time.Minute)
	assert.ElementsMatch(t, []string{"stuck", "late"}, h.drain())
	h.clock.Step(30 * time.Minute)
	assert.ElementsMatch(t, []string{"stuck", "late"}, h.drain())

	var polls []time.Time
	for _, c := range h.tools.requests("fixture.check") {
		if c.args["subject"] == "fixture/stuck" {
			polls = append(polls, c.at)
		}
	}
	assert.Equal(t, []time.Time{t0, t0.Add(30 * time.Minute), t0.Add(time.Hour)}, polls)

	stuck := h.get("stuck")
	assert.Equal(t, "escalated", stuck.Status.Outcome)
	require.NotNil(t, stuck.Status.Escalation)
	assert.Contains(t, stuck.Status.Escalation.Reason, "deadline 2026-11-23T10:00:00Z")
	assert.Contains(t, stuck.Status.Escalation.Reason, "re-observed")
	notices := h.tools.requests("fixture.notify")
	require.Len(t, notices, 1, "one notice")
	assert.Equal(t, "fixture/stuck", notices[0].args["subject"])
	assert.Equal(t, stuck.Status.Escalation.Reason, notices[0].args["text"])

	late := h.get("late")
	assert.Equal(t, "done", late.Status.Outcome)
	assert.Equal(t, []string{"WAITING"}, late.Status.Visited)
	assert.False(t, h.clock.HasWaiters(), "ended runs have no wake")
}

func TestTheHistoryOutlivesTheRun(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("s8", 1, specS8)
	h.tools.answer("fixture.check", text(`{"status":"done"}`))
	h.createRun("s8-1", "s8", "fixture/1")
	h.reconcile("s8-1")
	const want = "entered:STARTING:,called:STARTING:task,entered:WAITING:,observed:WAITING:check,ended:WAITING:"
	assert.Equal(t, want, h.rows("s8-1"))
	assert.True(t, h.get("s8-1").Status.Ended)

	require.NoError(t, h.client.Delete(h.ctx, h.get("s8-1")))
	assert.Equal(t, RequeueNone, h.reconcile("s8-1"))
	err := h.client.Get(h.ctx, key("s8-1"), &musterv1alpha1.ProcedureRun{})
	assert.True(t, apierrors.IsNotFound(err), "the finalizer is removed: %v", err)
	assert.Equal(t, want, h.rows("s8-1"), "deleting the run leaves its rows")
	assert.Equal(t, RequeueNone, h.reconcile("s8-1"), "a run that is gone is forgotten")
}

func TestARunWaitsForItsRowsToBeWritten(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.createRun("unwritten", "a", "fixture/1")
	h.history.fail(true)

	assert.Equal(t, RequeueBackoff, h.reconcile("unwritten"))
	assert.Equal(t, RequeueBackoff, h.reconcile("unwritten"))
	assert.Zero(t, h.tools.total(), "no call before the row that precedes it is written")
	assert.Equal(t, "STARTING", h.get("unwritten").Status.State)
	assert.Empty(t, h.rows("unwritten"))

	require.NoError(t, h.client.Delete(h.ctx, h.get("unwritten")))
	assert.Equal(t, RequeueBackoff, h.reconcile("unwritten"))
	assert.Contains(t, h.get("unwritten").Finalizers, Finalizer, "the run stays until its rows are written")

	h.history.fail(false)
	assert.Equal(t, RequeueNone, h.reconcile("unwritten"))
	assert.Equal(t, "entered:STARTING:", h.rows("unwritten"))
	assert.True(t, apierrors.IsNotFound(h.client.Get(h.ctx, key("unwritten"), &musterv1alpha1.ProcedureRun{})))
}

func TestAClosedFenceMakesNoCallAndNoWrite(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.createRun("fenced", "a", "fixture/1")
	rv := h.get("fenced").ResourceVersion
	h.fence.set(errors.New("fenced"))

	assert.Equal(t, RequeueNone, h.reconcile("fenced"))
	assert.Zero(t, h.tools.total())
	assert.Equal(t, rv, h.get("fenced").ResourceVersion)

	h.fence.set(nil)
	h.tools.onCall = func(ref string) {
		if ref == "fixture.mark" {
			h.fence.set(errors.New("fenced while the call was in flight"))
		}
	}
	assert.Equal(t, RequeueNone, h.reconcile("fenced"))
	assert.Equal(t, 1, h.tools.count("fixture.mark"))
	assert.Zero(t, h.tools.count("fixture.start"), "no call once the fence closed")
	assert.Equal(t, 0, h.get("fenced").Status.Step, "the answer is not written past the fence")

	h.tools.onCall = nil
	h.fence.set(nil)
	h.reconcile("fenced")
	marks := h.tools.requests("fixture.mark")
	require.Len(t, marks, 2, "the call in flight is made again")
	assert.Equal(t, marks[0].key, marks[1].key, "with the same key")
	assert.Equal(t, "WAITING", h.get("fenced").Status.State)
}

func TestTransientFailuresRetryWithTheSameKey(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.tools.answer("fixture.mark", func(n int, _ map[string]any) (*mcp.CallToolResult, error) {
		if n <= 6 {
			return nil, errors.New("request failed with status 503: overloaded")
		}
		return mcp.NewToolResultText(`{"marked":true}`), nil
	})
	h.createRun("flaky", "a", "fixture/1")

	assert.Equal(t, RequeueBackoff, h.reconcile("flaky"))
	assert.Equal(t, 5, h.tools.count("fixture.mark"))
	assert.Equal(t, 0, h.get("flaky").Status.Step, "a transient failure changes nothing")

	assert.Equal(t, RequeueNone, h.reconcile("flaky"))
	marks := h.tools.requests("fixture.mark")
	require.Len(t, marks, 7)
	for _, m := range marks {
		assert.Equal(t, "uid-flaky/STARTING/1/#1", m.key)
	}
	assert.Equal(t, "WAITING", h.get("flaky").Status.State)
}

func TestARefusedCallHolds(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.tools.answer("fixture.start", func(int, map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("not allowed"), nil
	})
	h.createRun("refused", "a", "fixture/1")
	h.reconcile("refused")
	run := h.get("refused")
	assert.False(t, run.Status.Ended)
	require.Len(t, run.Status.Refusals, 1)
	assert.Contains(t, run.Status.Refusals[0].Reason, "not allowed")
	entries, err := h.memory.List(h.ctx, "uid-refused")
	require.NoError(t, err)
	assert.Equal(t, "refusal", entries[2].Outcome)
}

func TestADryRunHoldsWritesAndEnds(t *testing.T) {
	h := newHarness(t)
	h.tools.readOnly["fixture.mark"] = true
	h.applyProcedure("dry", 1, strings.Replace(specA, "mode: live", "mode: dryRun", 1))
	h.createRun("dry-1", "dry", "fixture/1")
	h.reconcile("dry-1")

	run := h.get("dry-1")
	assert.True(t, run.Status.Ended)
	assert.Equal(t, "dryRun", run.Status.Outcome)
	assert.Equal(t, 1, h.tools.count("fixture.mark"), "a read-only tool is called")
	assert.Zero(t, h.tools.count("fixture.start"), "a write is held")
	assert.Equal(t, 1, run.Status.HeldWrites)
	require.NotNil(t, run.Status.DryRun)
	require.NotNil(t, run.Status.DryRun.StoppedAt)
	assert.Equal(t, "STARTING", run.Status.DryRun.StoppedAt.State)
	assert.Equal(t, "task", run.Status.DryRun.StoppedAt.Step)
	assert.Equal(t, "unknown-result", run.Status.DryRun.StoppedAt.Why)
	assert.Equal(t, "entered:STARTING:,called:STARTING:#1,held:STARTING:task,entered:WAITING:,ended:WAITING:", h.rows("dry-1"))
	entries, err := h.memory.List(h.ctx, "uid-dry-1")
	require.NoError(t, err)
	assert.Equal(t, history.KindHeld, entries[2].Kind)
	assert.Equal(t, "not-read-only", entries[2].Outcome)
	assert.Equal(t, "uid-dry-1/STARTING/1/task", entries[2].IdempotencyKey)
}

func TestAnUnservedToolIsRetriedWithBackoff(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	delete(h.tools.readOnly, "fixture.mark")
	h.createRun("unserved", "a", "fixture/1")
	assert.Equal(t, RequeueBackoff, h.reconcile("unserved"))
	assert.Zero(t, h.tools.total())

	h.tools.readOnly["fixture.mark"] = false
	delete(h.tools.readOnly, "fixture.check")
	assert.Equal(t, RequeueNone, h.reconcile("unserved"), "all readers retry on the shared clock")
	assert.Equal(t, "WAITING", h.get("unserved").Status.State)
	assert.Zero(t, h.tools.count("fixture.check"))
}

func TestObservationRequiresAReadOnlyTool(t *testing.T) {
	for _, mode := range []string{"dryRun", "live"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			h.applyProcedure("p", 1, strings.Replace(specD, "mode: live", "mode: "+mode, 1))
			h.tools.readOnly["fixture.check"] = false
			h.createRun("observe", "p", "fixture/1")
			assert.Equal(t, RequeueNone, h.reconcile("observe"))
			assert.Zero(t, h.tools.total())

			h.tools.readOnly["fixture.check"] = true
			h.clock.Step(DefaultPollInterval)
			h.reconcile("observe")
			assert.Equal(t, 1, h.tools.count("fixture.check"))
		})
	}
}

func TestAFailedPollChangesNothingAndTriesAgain(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.tools.answer("fixture.check", func(n int, _ map[string]any) (*mcp.CallToolResult, error) {
		if n == 1 {
			return nil, errors.New("connection refused")
		}
		return mcp.NewToolResultError("no such task"), nil
	})
	h.createRun("polls", "a", "fixture/1")
	h.reconcile("polls")
	rv := h.get("polls").ResourceVersion

	h.clock.Step(time.Minute)
	assert.Equal(t, []string{"polls"}, h.drain(), "a failed poll tries again a minute later")
	assert.Equal(t, 2, h.tools.count("fixture.check"))
	assert.Equal(t, rv, h.get("polls").ResourceVersion, "a refused poll changes nothing either")
}

func TestAStatusTheRevisionCantFollowBlocksTheRunOnce(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("a", 1, specA)
	h.tools.answer("fixture.check", func(int, map[string]any) (*mcp.CallToolResult, error) { return nil, nil })
	h.createRun("lost", "a", "fixture/1")
	h.reconcile("lost")
	assert.Equal(t, 1, h.tools.count("fixture.check"), "a poll without an answer is a failed poll")
	assert.Equal(t, "WAITING", h.get("lost").Status.State)

	run := h.get("lost")
	run.Status.State = "GONE"
	require.NoError(t, h.client.Status().Update(h.ctx, run))
	h.restart()
	h.reconcile("lost")
	blocked := condition(h.get("lost").Status.Conditions, ConditionBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, ReasonInvalidStatus, blocked.Reason)
	assert.Contains(t, blocked.Message, `no state "GONE"`)
	rv := h.get("lost").ResourceVersion
	h.reconcile("lost")
	assert.Equal(t, rv, h.get("lost").ResourceVersion, "the condition is written once, not removed and set again")

	run = h.get("lost")
	run.Status.State = "WAITING"
	require.NoError(t, h.client.Status().Update(h.ctx, run))
	h.reconcile("lost")
	assert.Nil(t, condition(h.get("lost").Status.Conditions, ConditionBlocked), "a status it can follow again unblocks it")
}
