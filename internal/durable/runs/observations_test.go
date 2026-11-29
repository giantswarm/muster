package runs

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func (h *harness) observations() []v1.Observation {
	h.t.Helper()
	var list v1.ObservationList
	require.NoError(h.t, h.client.List(h.ctx, &list))
	return list.Items
}

func TestObservationOnePollForOneHundredRuns(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("item", 1, specD)
	for i := range 100 {
		name := fmt.Sprintf("item-%d", i)
		h.createRun(name, "item", "shared")
		h.reconcile(name)
	}
	h.drain()
	require.Equal(t, 1, h.tools.count("fixture.check"))
	entries := h.observations()
	require.Len(t, entries, 1)
	obs := entries[0]
	require.Equal(t, 100, obs.Status.Readers)
	require.Equal(t, obs.Name, h.get("item-99").Status.Wait.Ref)
	require.Equal(t, "fixture", obs.Spec.Server)
	require.JSONEq(t, `{"subject":"shared"}`, string(obs.Spec.Arguments.Raw))

	for i := 1; i <= 2; i++ {
		h.clock.Step(time.Minute)
		h.drain()
		require.Equal(t, i+1, h.tools.count("fixture.check"))
	}
	h.tools.answer("fixture.check", text(`{"status":"done"}`))
	h.clock.Step(time.Minute)
	h.drain()
	require.Equal(t, 4, h.tools.count("fixture.check"))
	for i := range 100 {
		require.Equal(t, "done", h.get(fmt.Sprintf("item-%d", i)).Status.Outcome)
	}
	require.Empty(t, h.observations())
	h.clock.Step(5 * time.Minute)
	require.Empty(t, h.drain())
	require.Equal(t, 4, h.tools.count("fixture.check"))
}

func TestObservationWaitFreshnessAndDeadline(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("item", 1, `
start: WAITING
observe:
  issue: {tool: fixture.issue}
  checks: {tool: fixture.check}
  unused: {tool: fixture.unused}
let:
  ready: "${ checks.ready }"
states:
  WAITING:
    steps:
    - waitUntil: {ci: ready, closed: issue.closed}
      deadline: "${ '90s' }"
      atDeadline: {end: timeout}
    transitions: [{end: done}]
`)
	offline := func(int, map[string]any) (*mcp.CallToolResult, error) { return nil, errors.New("offline") }
	h.serve("fixture.issue", true, offline)
	h.tools.answer("fixture.check", text(`{"ready":false}`))
	h.createRun("item", "item", "subject")
	h.reconcile("item")
	w := h.get("item").Status.Wait
	require.Equal(t, "states.WAITING.steps.0", w.On)
	require.Equal(t, []string{"ci", "closed"}, w.Unmet)
	require.Nil(t, w.Readings["closed"]["issue"].LastAnswerAt)
	require.Equal(t, t0, w.Readings["ci"]["checks"].LastAnswerAt.UTC())
	require.Equal(t, t0, w.UnobservedSince.UTC())
	h.clock.Step(time.Minute)
	h.tools.answer("fixture.issue", text(`{"closed":true}`))
	h.drain()
	w = h.get("item").Status.Wait
	require.Nil(t, w.UnobservedSince)
	require.Equal(t, []string{"ci"}, w.Unmet)
	require.NotContains(t, w.Readings, "closed")
	h.tools.answer("fixture.check", offline)
	h.clock.Step(30 * time.Second)
	h.drain()
	run := h.get("item")
	require.False(t, run.Status.Ended)
	require.False(t, meta.IsStatusConditionTrue(run.Status.Conditions, engine.ConditionStalled))
	require.Equal(t, t0.Add(time.Minute), run.Status.Wait.UnobservedSince.UTC())
	require.Equal(t, 3, h.tools.count("fixture.check"))
	h.clock.Step(10 * time.Second)
	require.EqualValues(t, 1, h.points("muster.observation.unobserved")["/muster/fixture/check"])
	require.EqualValues(t, 40, h.points("muster.observation.freshness")["/muster/fixture/check"])
	require.EqualValues(t, 3, h.points("muster.observation.polls")["/muster/fixture/check"])
	require.EqualValues(t, 1, h.points("muster.procedure_waits_past_deadline")["muster/item"])
	h.tools.answer("fixture.check", text(`{"ready":false}`))
	h.clock.Step(50 * time.Second)
	h.drain()
	require.Equal(t, "timeout", h.get("item").Status.Outcome)
	require.Zero(t, h.tools.count("fixture.unused"))
	require.Contains(t, h.rows("item"), "states.WAITING.steps.0")
}

func TestObservationReleasesLastStateReader(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("item", 1, `
start: A
observe:
  board: {tool: fixture.board}
  issue: {tool: fixture.issue, args: {subject: "${ subject }"}}
let:
  closed: "${ subject in board.closed }"
always:
- {when: "issue.cancelled", in: [B], end: cancelled}
states:
  A:
    steps: [{waitUntil: closed, deadline: 1h, atDeadline: pass}]
    transitions: [{to: B}]
  B:
    steps: [{waitUntil: "issue.done", deadline: 1h, atDeadline: pass}]
    transitions: [{end: done}]
`)
	h.serve("fixture.board", true, text(`{"closed":[]}`))
	h.serve("fixture.issue", true, text(`{"done":false,"cancelled":false}`))
	for _, name := range []string{"one", "two"} {
		h.createRun(name, "item", name)
		h.reconcile(name)
	}
	h.drain()
	require.Zero(t, h.tools.count("fixture.issue"))
	for _, closed := range []string{`["one"]`, `["one","two"]`} {
		h.tools.answer("fixture.board", text(`{"closed":`+closed+`}`))
		h.clock.Step(time.Minute)
		h.drain()
		if closed == `["one"]` {
			for _, o := range h.observations() {
				require.Equal(t, 1, o.Status.Readers)
			}
		}
	}
	require.Equal(t, 3, h.tools.count("fixture.board"))
	h.clock.Step(5 * time.Minute)
	h.drain()
	for _, o := range h.observations() {
		require.Equal(t, "issue", o.Spec.Tool)
	}
	require.Equal(t, 3, h.tools.count("fixture.board"))
}

func TestObservationBoundsNamespacesAndConcurrentReads(t *testing.T) {
	h := newHarness(t)
	h.c.cfg.MinPollInterval = time.Minute
	h.c.cfg.MaxPollInterval = 10 * time.Minute
	h.tools.answer("fixture.check", func(_ int, args map[string]any) (*mcp.CallToolResult, error) {
		r := mcp.NewToolResultText(`{"ok":true}`)
		ms := 1000
		if args["speed"] == "slow" {
			ms = 3600000
		}
		r.Meta = mcp.NewMetaFromMap(map[string]any{MetaNextPollMs: ms})
		return r, nil
	})
	var wg sync.WaitGroup
	for _, ns := range []string{"org-a", "org-b"} {
		for _, speed := range []string{"slow", "fast"} {
			for range 10 {
				wg.Go(func() {
					_, err := h.c.read(h.ctx, ns, engine.Action{Tool: "fixture.check", Args: map[string]any{"speed": speed}}, time.Time{}, false)
					if err != nil {
						t.Error(err)
					}
				})
			}
		}
	}
	wg.Wait()
	require.Equal(t, 4, h.tools.count("fixture.check"))
	for _, tc := range []struct {
		step  time.Duration
		count int
	}{{time.Second, 4}, {time.Minute - time.Second, 5}, {9 * time.Minute, 7}} {
		h.clock.Step(tc.step)
		for _, speed := range []string{"slow", "fast"} {
			_, err := h.c.read(h.ctx, "org-a", engine.Action{Tool: "fixture.check", Args: map[string]any{"speed": speed}}, time.Time{}, false)
			require.NoError(t, err)
		}
		require.Equal(t, tc.count, h.tools.count("fixture.check"))
	}
}

func TestObservationDeadlineWakesTriggerAndOtherWaiters(t *testing.T) {
	h := newHarness(t)
	registerPrincipals(t)
	trigger := &v1.Trigger{ObjectMeta: metav1.ObjectMeta{Name: "board", Namespace: ns, Generation: 1}, Spec: v1.TriggerSpec{
		Procedure: "other", Subject: "item", Source: v1.TriggerSource{Tool: "fixture.check", Items: "result.items", Key: "item", Version: "item"},
	}}
	h.tools.answer("fixture.check", text(`{"status":"open","items":[]}`))
	// All three readers render the same empty argument object.
	spec := strings.Replace(specD, `args: { subject: "${ subject }" }`, "args: {}", 1)
	for name, deadline := range map[string]string{"item": "30s", "other": "1d"} {
		h.applyProcedure(name, 1, strings.Replace(spec, "1d", deadline, 1))
		h.createRun(name, name, name)
		h.reconcile(name)
	}
	require.NoError(t, h.client.Create(h.ctx, trigger))
	require.NoError(t, h.c.reconcileTrigger(h.ctx, item{kindTrigger, key("board")}))
	require.Equal(t, 1, h.tools.count("fixture.check"))
	h.clock.Step(30 * time.Second)
	h.tools.answer("fixture.check", text(`{"status":"done","items":["changed"]}`))
	h.drain()
	require.Equal(t, 2, h.tools.count("fixture.check"))
	require.Equal(t, "done", h.get("other").Status.Outcome)
	var runs v1.ProcedureRunList
	require.NoError(t, h.client.List(h.ctx, &runs))
	require.Len(t, runs.Items, 3)
	require.NoError(t, h.client.Delete(h.ctx, trigger))
	require.NoError(t, h.c.reconcileTrigger(h.ctx, item{kindTrigger, key("board")}))
	h.drain()
	require.Empty(t, h.observations())
}

func TestObservationFailureBeforeFirstAnswerAndAfterHandover(t *testing.T) {
	h := newHarness(t)
	spec := strings.Replace(specD, `waitUntil: "check.status == 'done'"`, `waitUntil: {finished: "check.status == 'done'"}`, 1)
	h.applyProcedure("job", 1, spec)
	offline := func(int, map[string]any) (*mcp.CallToolResult, error) { return nil, errors.New("source unavailable") }
	h.tools.answer("fixture.check", offline)
	h.createRun("job", "job", "one")
	h.reconcile("job")
	h.drain()
	first := h.get("job").Status.Wait
	require.Equal(t, []string{"finished"}, first.Unmet)
	require.Nil(t, first.Readings["finished"][first.Ref].LastAnswerAt)
	require.Nil(t, h.observations()[0].Status.LastAnswerAt)
	h.clock.Step(time.Minute)
	h.tools.answer("fixture.check", text(`{"status":"running"}`))
	h.drain()
	last := h.clock.Now()
	obs := h.observations()[0]
	require.Equal(t, last, obs.Status.LastAnswerAt.UTC())
	h.c.forgetAll()
	h.restart()
	require.NoError(t, h.c.sources.restore(h.ctx))
	h.clock.Step(time.Minute)
	h.tools.answer("fixture.check", offline)
	h.reconcile("job")
	h.drain()
	obs = h.observations()[0]
	require.Equal(t, last, obs.Status.LastAnswerAt.UTC())
	require.Equal(t, last, obs.Status.Condition.Since.UTC())
	require.Equal(t, last, h.get("job").Status.Wait.UnobservedSince.UTC())
	require.Equal(t, 3, h.tools.count("fixture.check"))
}

func TestObservationDeadlineCrossedDuringPoll(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("job", 1, strings.Replace(specD, "deadline: 1d", "deadline: 5s", 1))
	h.tools.answer("fixture.check", func(n int, _ map[string]any) (*mcp.CallToolResult, error) {
		if n == 1 {
			h.clock.Step(5 * time.Second)
			return mcp.NewToolResultText(`{"status":"pending"}`), nil
		}
		return mcp.NewToolResultText(`{"status":"done"}`), nil
	})
	h.createRun("job", "job", "one")
	h.reconcile("job")
	require.Equal(t, 2, h.tools.count("fixture.check"))
	require.Equal(t, "done", h.get("job").Status.Outcome)
}

func TestObservationMixedInlineAndNamedInputs(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("pair", 1, `
start: WAITING
observe: {gate: {tool: fixture.gate}}
states:
  WAITING:
    steps:
    - id: check
      observe: fixture.check
      waitUntil: {approval: gate.approved, completed: "check.status == 'done'"}
      deadline: 30s
      atDeadline: {end: timeout}
    transitions: [{end: done}]
`)
	h.serve("fixture.gate", true, text(`{"approved":false}`))
	h.createRun("job", "pair", "one")
	h.reconcile("job")
	w := h.get("job").Status.Wait
	require.Len(t, w.Readings["approval"], 1)
	require.Contains(t, w.Readings["approval"], "gate")
	require.Len(t, w.Readings["completed"], 1)
	require.Contains(t, w.Readings["completed"], w.Ref)
	h.tools.answer("fixture.gate", func(int, map[string]any) (*mcp.CallToolResult, error) { return nil, errors.New("offline") })
	h.clock.Step(30 * time.Second)
	h.drain()
	require.False(t, h.get("job").Status.Ended)
	require.NotNil(t, h.get("job").Status.Wait.UnobservedSince)
	h.tools.answer("fixture.gate", text(`{"approved":false}`))
	h.clock.Step(time.Minute)
	h.drain()
	require.Equal(t, "timeout", h.get("job").Status.Outcome)
}

func TestObservationFailingSourceKeepsItsLastPace(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("job", 1, specD)
	h.tools.answer("fixture.check", func(int, map[string]any) (*mcp.CallToolResult, error) {
		r := mcp.NewToolResultText(`{"status":"running"}`)
		r.Meta = mcp.NewMetaFromMap(map[string]any{MetaNextPollMs: float64((5 * time.Minute).Milliseconds())})
		return r, nil
	})
	h.createRun("job", "job", "one")
	h.reconcile("job")
	h.drain()
	answered := h.clock.Now()
	h.tools.answer("fixture.check", func(int, map[string]any) (*mcp.CallToolResult, error) { return nil, errors.New("source unavailable") })
	h.clock.Step(5 * time.Minute)
	h.drain()
	require.Equal(t, 2, h.tools.count("fixture.check"))
	for range 4 {
		h.clock.Step(time.Minute)
		h.drain()
		require.Equal(t, 2, h.tools.count("fixture.check"), "a failure is retried at the source's last pace, not the default")
	}
	h.clock.Step(time.Minute)
	h.drain()
	require.Equal(t, 3, h.tools.count("fixture.check"))
	require.Equal(t, answered, h.get("job").Status.Wait.UnobservedSince.UTC())
}
