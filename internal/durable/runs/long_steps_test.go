package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
)

// fixture applies the Procedure spec of a scenario contract as name.
func (h *harness) fixture(name, file string) {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "language", file+".yaml"))
	require.NoError(h.t, err)
	proc := h.applyProcedure(name, 1, string(data))
	require.Equal(h.t, int64(1), proc.Status.CurrentRevision, "%+v", proc.Status.Conditions)
}

func (h *harness) result(name, step string) any {
	h.t.Helper()
	st := h.get(name).Status
	require.NotNil(h.t, st.Results)
	var results map[string]any
	require.NoError(h.t, json.Unmarshal(st.Results.Raw, &results))
	return results[step]
}

func TestFollowedTaskSurvivesRestartAndCancelsOnExit(t *testing.T) {
	for _, tc := range []struct {
		fixture, outcome string
		cleanup          int
	}{{"followed-task", "withdrawn", 0}, {"interrupted", "cancelled", 1}} {
		t.Run(tc.fixture, func(t *testing.T) {
			h := newHarness(t)
			h.fixture("work", tc.fixture)
			h.serve("pro.get_issue_details", true, text(`{"status":"Up Next"}`))
			h.serve("beekeeper.offer_task", false, text(`{}`))
			h.tools.answer("beekeeper.offer_task", func(n int, _ map[string]any) (*mcp.CallToolResult, error) {
				if n == 1 {
					return nil, errors.New("network unavailable")
				}
				return mcp.NewToolResultText(`{"handle":"task-1"}`), nil
			})
			h.serve("beekeeper.task", true, text(`{"handle":"task-1","state":"Running","ended":false,"turns":4}`))
			h.serve("beekeeper.cancel_task", false, text(`{"cancelled":true}`))
			h.serve("pro.unclaim_issue", false, text(`{}`))
			h.createRun("work-1", "work", "fixture/item")
			h.reconcile("work-1")
			starts := h.tools.requests("beekeeper.offer_task")
			require.Len(t, starts, 2)
			require.NotEmpty(t, starts[0].key)
			assert.Equal(t, starts[0].key, starts[1].key)
			require.Equal(t, "finished", h.get("work-1").Status.Wait.On)
			assert.Equal(t, float64(4), h.result("work-1", "impl").(map[string]any)["turns"])
			h.restart()
			h.tools.answer("beekeeper.task", text(`{"handle":"task-1","state":"Running","ended":false,"turns":9}`))
			h.reconcile("work-1")
			assert.Equal(t, float64(9), h.result("work-1", "impl").(map[string]any)["turns"])
			h.tools.answer("pro.get_issue_details", text(`{"status":"Backlog"}`))
			h.clock.Step(time.Minute)
			h.reconcile("work-1")
			require.Equal(t, tc.outcome, h.get("work-1").Status.Outcome)
			h.restart()
			h.reconcile("work-1")
			cancel := h.tools.requests("beekeeper.cancel_task")
			require.Len(t, cancel, 1)
			assert.Equal(t, "task-1", cancel[0].args["handle"])
			assert.Equal(t, tc.cleanup, h.tools.count("pro.unclaim_issue"))
			assert.Len(t, h.tools.requests("beekeeper.offer_task"), 2)
		})
	}
}

func TestLostTaskAndSilentHeartbeat(t *testing.T) {
	h := newHarness(t)
	h.fixture("work", "lost-task")
	h.serve("beekeeper.cancel_task", false, text(`{}`))
	h.serve("beekeeper.offer_task", false, text(`{}`))
	h.tools.answer("beekeeper.offer_task", func(n int, _ map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(fmt.Sprintf(`{"handle":"task-%d"}`, n)), nil
	})
	h.serve("beekeeper.task", true, text(`{"state":"Running","ended":false,"heartbeatAt":"2026-11-23T09:00:00Z"}`))
	h.createRun("work-1", "work", "fixture/item")
	h.reconcile("work-1")
	h.clock.Step(time.Minute)
	h.tools.answer("beekeeper.task", func(int, map[string]any) (*mcp.CallToolResult, error) { return nil, errors.New("unavailable") })
	h.reconcile("work-1")
	first := h.get("work-1").Status.Wait.UnobservedSince
	require.NotNil(t, first)
	h.clock.Step(time.Hour)
	h.reconcile("work-1")
	assert.Equal(t, first, h.get("work-1").Status.Wait.UnobservedSince)
	assert.False(t, meta.IsStatusConditionTrue(h.get("work-1").Status.Conditions, engine.ConditionStalled))
	h.clock.Step(time.Minute)
	h.tools.answer("beekeeper.task", text(`{"state":"Running","ended":false,"heartbeatAt":"2026-11-23T09:00:00Z"}`))
	h.reconcile("work-1")
	stall := meta.FindStatusCondition(h.get("work-1").Status.Conditions, engine.ConditionStalled)
	require.NotNil(t, stall)
	assert.Equal(t, "HeartbeatSilent", stall.Reason)
	h.tools.answer("beekeeper.task", text(`{"state":"Lost","ended":true,"outcome":"lost"}`))
	h.clock.Step(time.Minute)
	h.reconcile("work-1")
	st := h.get("work-1").Status
	require.Equal(t, "escalated", st.Outcome)
	assert.Contains(t, st.Escalation.Reason, "2/2")
	starts := h.tools.requests("beekeeper.offer_task")
	require.Len(t, starts, 2)
	assert.NotEqual(t, starts[0].key, starts[1].key)
	assert.False(t, meta.IsStatusConditionTrue(st.Conditions, engine.ConditionStalled))
	assert.Zero(t, h.tools.count("beekeeper.cancel_task"))
}

func TestAskReobservesAndRecordsTheAnswer(t *testing.T) {
	h := newHarness(t)
	h.fixture("default", "file-actions")
	h.fixture("team", "repo-ci")
	h.serve("klaus.create_decision", false, text(`{}`))
	h.tools.answer("klaus.create_decision", func(_ int, args map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(fmt.Sprintf(`{"decision":"for-%s"}`, args["to"])), nil
	})
	h.serve("klaus.decision", true, text(`{"state":"open"}`))
	h.createRun("weekly", "default", "meetings")
	h.reconcile("weekly")
	require.Equal(t, "bob", h.get("weekly").Status.Wait.Party)
	for _, name := range []string{"first", "second"} {
		h.createRun(name, "team", name)
		r := h.get(name)
		r.Spec.Args = &apiextensionsv1.JSON{Raw: []byte(`{"repo":"example/repo"}`)}
		require.NoError(t, h.client.Update(h.ctx, r))
		h.reconcile(name)
	}
	calls := h.tools.requests("klaus.create_decision")
	require.Len(t, calls, 3)
	assert.Equal(t, calls[1].key, calls[2].key)
	assert.NotEqual(t, calls[0].key, calls[1].key)
	h.clock.Step(time.Hour)
	h.restart()
	h.reconcile("weekly")
	require.Equal(t, "filed", h.get("weekly").Status.Outcome)
	assert.Equal(t, true, h.result("weekly", "confirm").(map[string]any)["defaulted"])
	assert.Contains(t, h.rows("weekly"), "answered:CONFIRMING:confirm")
	h.clock.Step(time.Hour)
	escalateTo := h.procedure("team").Spec.States["ASKING"].Steps[0].EscalateTo
	require.NotEmpty(t, escalateTo)
	for _, name := range []string{"first", "second"} {
		h.reconcile(name)
		w := h.get(name).Status.Wait
		require.NotNil(t, w)
		assert.Equal(t, escalateTo, w.Party)
		assert.Equal(t, "for-"+escalateTo, w.Ref)
	}
	calls = h.tools.requests("klaus.create_decision")
	require.Len(t, calls, 5)
	assert.Equal(t, calls[3].key, calls[4].key)
	assert.NotEqual(t, calls[1].key, calls[3].key)
	h.tools.answer("klaus.decision", text(`{"state":"answered","answer":"hold-merges","by":"carol"}`))
	h.clock.Step(5 * time.Minute)
	for _, name := range []string{"first", "second"} {
		h.reconcile(name)
		require.Equal(t, "held", h.get(name).Status.Outcome)
		assert.Equal(t, "carol", h.result(name, "predictable").(map[string]any)["by"])
		assert.Contains(t, h.rows(name), "answered:ASKING:predictable")
	}
}

func TestRuleRecordsInputsAndValuesRead(t *testing.T) {
	h := newHarness(t)
	h.fixture("classify", "bug-triage")
	h.serve("pro.get_issue_details", true, text(`{"title":"failure","labels":["outage"]}`))
	h.serve("pro.update_issue_field", false, text(`{}`))
	h.createRun("bug", "classify", "fixture/bug")
	h.reconcile("bug")
	require.Equal(t, "classified", h.get("bug").Status.Outcome)
	rows, err := h.memory.List(h.ctx, "uid-bug")
	require.NoError(t, err)
	var decisions int
	for _, row := range rows {
		if row.Kind == "decided" {
			decisions++
			var data map[string]any
			require.NoError(t, json.Unmarshal(row.Arguments, &data))
			assert.Equal(t, "critical", row.Outcome)
			assert.Equal(t, float64(1), data["revision"])
			assert.Equal(t, "failure", data["inputs"].(map[string]any)["title"])
			assert.Equal(t, []any{"outage", "data-loss"}, data["seen"].(map[string]any)["outageLabels"])
			assert.Contains(t, data["rule"], "outageLabels")
		}
	}
	assert.Equal(t, 1, decisions)
}

func TestParentFollowsNewChildrenAndCancelsOnlyOnCancellation(t *testing.T) {
	for _, cancel := range []bool{true, false} {
		t.Run(fmt.Sprint("cancel-", cancel), func(t *testing.T) {
			h := newHarness(t)
			h.fixture("fan-out-change", "fan-out-change")
			h.fixture("fan-out", "fan-out")
			h.serve("fixture.item", true, text(`{"repos":["a","b"],"withdrawn":false}`))
			h.serve("fixture.check", true, text(`{"status":"running"}`))
			h.createRun("parent", "fan-out", "fixture/p")
			h.reconcile("parent")
			require.Len(t, h.get("parent").Status.Children["changes"], 2)
			h.tools.answer("fixture.item", text(`{"repos":["a","b","c","c"],"withdrawn":false}`))
			h.clock.Step(time.Minute)
			h.reconcile("parent")
			children := h.get("parent").Status.Children["changes"]
			require.Equal(t, []string{"fan-out-change-fixture-p-a-1", "fan-out-change-fixture-p-b-1", "fan-out-change-fixture-p-c-1"}, children)
			for _, child := range children {
				// The controller-runtime fake doesn't assign UIDs like an API server.
				cr := h.get(child)
				cr.UID = types.UID(child)
				require.NoError(t, h.client.Update(h.ctx, cr))
				h.reconcile(child)
				assert.Equal(t, "parent", cr.Labels["muster.giantswarm.io/parent"])
			}
			h.restart()
			h.reconcile("parent")
			views := h.result("parent", "changes").([]any)
			require.Len(t, views, 3)
			assert.Equal(t, "CHECKING", views[1].(map[string]any)["state"])
			if cancel {
				h.tools.answer("fixture.item", text(`{"withdrawn":true,"repos":["a","b","c"]}`))
			} else {
				h.tools.answer("fixture.check", text(`{"status":"done"}`))
				h.clock.Step(time.Minute)
				h.reconcile(children[0])
			}
			h.clock.Step(time.Minute)
			h.reconcile("parent")
			require.True(t, h.get("parent").Status.Ended)
			if cancel {
				for _, child := range children {
					h.reconcile(child)
					assert.Equal(t, "cancelled", h.get(child).Status.Outcome)
				}
			} else {
				views = h.result("parent", "changes").([]any)
				assert.Equal(t, "done", views[0].(map[string]any)["outcome"])
				assert.Equal(t, []any{"CHECKING"}, views[0].(map[string]any)["visited"])
				assert.False(t, h.get(children[1]).Status.Ended)
				assert.Empty(t, h.get(children[1]).Annotations[CancelAnnotation])
			}
		})
	}
}

func TestChildStartYieldsToTheFenceAndToAnotherCreator(t *testing.T) {
	h := newHarness(t)
	h.fixture("fan-out-change", "fan-out-change")
	h.fixture("fan-out", "fan-out")
	h.serve("fixture.item", true, text(`{"repos":["a"],"withdrawn":false}`))
	h.serve("fixture.check", true, text(`{"status":"running"}`))
	h.createRun("parent", "fan-out", "fixture/p")
	// onList runs once, after the parent lists the child Procedure's runs.
	var onList func()
	h.intercept(interceptor.Funcs{List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
		err := c.List(ctx, list, opts...)
		lo := (&ctrlclient.ListOptions{}).ApplyOptions(opts)
		if hook := onList; hook != nil && lo.FieldSelector != nil && lo.FieldSelector.String() == "spec.procedure=fan-out-change" {
			onList = nil
			hook()
		}
		return err
	}})
	onList = func() { h.fence.set(errors.New("fenced")) }
	assert.Equal(t, RequeueNone, h.reconcile("parent"), "a replica that lost the lead stops quietly")
	assert.Empty(t, h.get("parent").Status.Children)

	h.fence.set(nil)
	onList = func() { h.createRun("fan-out-change-fixture-p-a-1", "fan-out-change", "fixture/p/a") }
	h.reconcile("parent")
	assert.Equal(t, []string{"fan-out-change-fixture-p-a-2"}, h.get("parent").Status.Children["changes"],
		"another creator took the first ordinal between the list and the create")
}
