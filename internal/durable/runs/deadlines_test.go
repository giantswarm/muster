package runs

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
)

func TestWaitReobservesBeforeEveryDeadlineAction(t *testing.T) {
	for _, tc := range []struct {
		action  string
		outcome string
	}{
		{"pass", "done"}, {"re-observe", ""}, {"{default: \"{'status':'default'}\"}", "done"}, {"escalate", "escalated"}, {`{end: "quiet"}`, "quiet"}, {`{to: "ESCALATED"}`, "escalated"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			h := newHarness(t)
			spec := strings.Replace(specD, "atDeadline: escalate", "atDeadline: "+tc.action, 1)
			h.applyProcedure("wait", 1, spec)
			h.createRun("run", "wait", "fixture/1")
			h.reconcile("run")
			w := h.get("run").Status.Wait
			require.NotNil(t, w)
			h.clock.Step(w.Deadline.Sub(t0) - time.Second)
			h.reconcile("run")
			assert.False(t, h.get("run").Status.Ended)
			n := h.tools.count("fixture.check")
			h.clock.Step(time.Second)
			h.reconcile("run")
			assert.Equal(t, n+1, h.tools.count("fixture.check"))
			assert.Equal(t, tc.outcome, h.get("run").Status.Outcome)
			if tc.outcome == "" {
				assert.Equal(t, w.Deadline.Add(24*time.Hour), h.get("run").Status.Wait.Deadline.Time)
			}
			if strings.HasPrefix(tc.action, "{default") {
				assert.Equal(t, "default", h.result("run", "check").(map[string]any)["status"])
			}
		})
	}
}

func TestWaitShowsUnmetAndOnlyActsOnFreshData(t *testing.T) {
	h := newHarness(t)
	h.fixture("wait", "named-wait")
	h.serve("pro.get_issue_details", true, text(`{"assignee":"","openBlockedBy":[1],"claim":null,"author":"alice"}`))
	h.createRun("run", "wait", "fixture/1")
	h.reconcile("run")
	w := h.get("run").Status.Wait
	require.NotNil(t, w)
	assert.Equal(t, "alice", w.Party)
	assert.Equal(t, []string{"assignee-set", "no-open-blocker"}, w.Unmet)
	h.tools.answer("pro.get_issue_details", text(`{"assignee":"bob","openBlockedBy":[1],"claim":null,"author":"alice"}`))
	h.clock.Step(time.Minute)
	h.reconcile("run")
	assert.Equal(t, []string{"no-open-blocker"}, h.get("run").Status.Wait.Unmet)
	h.tools.answer("pro.get_issue_details", func(int, map[string]any) (*mcp.CallToolResult, error) { return nil, errors.New("source unavailable") })
	h.clock.Step(time.Minute)
	h.reconcile("run")
	require.NotNil(t, h.get("run").Status.Wait.UnobservedSince)
	h.clock.Step(w.Deadline.Sub(h.clock.Now()) + 30*time.Minute)
	h.reconcile("run")
	require.False(t, h.get("run").Status.Ended)
	stall := meta.FindStatusCondition(h.get("run").Status.Conditions, engine.ConditionStalled)
	require.NotNil(t, stall)
	assert.Equal(t, "DeadlinePassed", stall.Reason)
	h.tools.answer("pro.get_issue_details", text(`{"assignee":"bob","openBlockedBy":[],"claim":null,"author":"alice"}`))
	h.clock.Step(time.Minute)
	h.reconcile("run")
	assert.Equal(t, "eligible", h.get("run").Status.Outcome)
	assert.False(t, meta.IsStatusConditionTrue(h.get("run").Status.Conditions, engine.ConditionStalled))
}

func TestWaitDeadlineUsesEarlierSuccessfulDurations(t *testing.T) {
	h := newHarness(t)
	h.fixture("ci", "historical-wait")
	h.serve("fixture.ci", true, text(`{"status":"pending"}`))
	for i := range 3 {
		name := fmt.Sprintf("run-%d", i)
		h.createRun(name, "ci", name)
		h.reconcile(name)
		assert.Equal(t, t0.Add(30*time.Minute), h.get(name).Status.Wait.Deadline.UTC())
	}
	h.clock.Step(25 * time.Minute)
	h.tools.answer("fixture.ci", text(`{"status":"done"}`))
	for i := range 3 {
		name := fmt.Sprintf("run-%d", i)
		h.reconcile(name)
		require.Equal(t, "done", h.get(name).Status.Outcome)
	}
	h.tools.answer("fixture.ci", text(`{"status":"pending"}`))
	h.createRun("fourth", "ci", "fixture/4")
	h.reconcile("fourth")
	assert.Equal(t, h.clock.Now().UTC().Add(50*time.Minute), h.get("fourth").Status.Wait.Deadline.UTC())
	h.restart()
	h.reconcile("fourth")
	assert.Equal(t, h.clock.Now().UTC().Add(50*time.Minute), h.get("fourth").Status.Wait.Deadline.UTC())
}
