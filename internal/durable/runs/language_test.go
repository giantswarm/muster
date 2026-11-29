package runs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/muster/v5/internal/durable/history"
)

// These are the Procedure specs used by the definition-language scenarios.
func (h *harness) definition(name string) {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "language", name+".yaml"))
	require.NoError(h.t, err)
	proc := h.applyProcedure(name, 1, string(data))
	require.Equal(h.t, int64(1), proc.Status.CurrentRevision, "%+v", proc.Status.Conditions)
}

func (h *harness) serve(name string, readonly bool, answer answerFunc) {
	h.t.Helper()
	h.tools.readOnly[name] = readonly
	h.tools.answer(name, answer)
}

func (h *harness) startLanguage(name, procedure string) {
	h.t.Helper()
	h.createRun(name, procedure, "fixture/"+name)
	h.reconcile(name)
}

func TestAttemptBudgetResetsWithoutReplayingAKey(t *testing.T) {
	h := newHarness(t)
	h.definition("fix-loop")
	h.serve("fixture.verify", true, text(`{"green":false}`))
	h.serve("fixture.fix", false, func(n int, _ map[string]any) (*mcp.CallToolResult, error) {
		if n == 1 {
			return nil, errors.New("503")
		}
		return mcp.NewToolResultText("{}"), nil
	})
	h.serve("klaus.create_decision", false, func(n int, _ map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(fmt.Sprintf(`{"decision":"d-%d"}`, n)), nil
	})
	h.serve("klaus.decision", true, text(`{"state":"open"}`))
	h.startLanguage("loop", "fix-loop")
	st := h.get("loop").Status
	require.Equal(t, "ESCALATED", st.State)
	require.Equal(t, "VERIFYING", st.Previous)
	require.Contains(t, st.Escalation.Reason, "2/2")
	require.Equal(t, "d-1", st.Wait.Ref)
	h.tools.answer("klaus.decision", func(_ int, args map[string]any) (*mcp.CallToolResult, error) {
		if args["decision"] == "d-1" {
			return mcp.NewToolResultText(`{"state":"answered","answer":"retry"}`), nil
		}
		return mcp.NewToolResultText(`{"state":"open"}`), nil
	})
	h.restart()
	h.reconcile("loop")
	st = h.get("loop").Status
	require.Equal(t, "d-2", st.Wait.Ref)
	require.Equal(t, 2, st.Attempts["FIXING"])
	calls := h.tools.requests("fixture.fix")
	require.Len(t, calls, 5)
	require.Equal(t, calls[0].key, calls[1].key)
	distinct := map[any]bool{}
	for _, c := range calls[1:] {
		distinct[c.key] = true
	}
	require.Len(t, distinct, 4)
}

func TestClassifiedRefusalSurvivesRestartAndNewArgumentsWakeIt(t *testing.T) {
	h := newHarness(t)
	h.definition("classified")
	h.serve("fixture.pr", true, text(`{"head":"old","comments":0}`))
	h.serve("fixture.label", false, text("{}"))
	h.serve("fixture.merge", false, func(_ int, args map[string]any) (*mcp.CallToolResult, error) {
		if args["head"] == "old" {
			return mcp.NewToolResultText(`{"verdict":"refused","reason":"review required"}`), nil
		}
		return mcp.NewToolResultText(`{"verdict":"merged"}`), nil
	})
	h.serve("fixture.notify", false, func(int, map[string]any) (*mcp.CallToolResult, error) {
		return nil, fmt.Errorf("notice: %w", mcp.ErrInternalError)
	})
	h.startLanguage("pull", "classified")
	st := h.get("pull").Status
	require.Len(t, st.Refusals, 1)
	require.Equal(t, "review required", st.Refusals[0].Reason)
	h.tools.answer("fixture.pr", text(`{"head":"old","comments":3}`))
	h.restart()
	h.reconcile("pull")
	require.Equal(t, st.Refusals, h.get("pull").Status.Refusals)
	h.tools.answer("fixture.pr", text(`{"head":"new","comments":3}`))
	h.clock.Step(time.Minute)
	h.reconcile("pull")
	st = h.get("pull").Status
	require.Empty(t, st.Refusals)
	require.Equal(t, "NOTIFYING", st.State)
	bug := condition(st.Conditions, "Bug")
	require.NotNil(t, bug)
	require.Equal(t, "CallBug", bug.Reason)
	h.reconcile("pull")
	require.Equal(t, 1, h.tools.count("fixture.notify"))
	require.Equal(t, float64(1), h.points("muster.procedure_bugs")["classified"])
	calls := h.tools.requests("fixture.merge")
	require.Len(t, calls, 2)
	require.NotEqual(t, calls[0].key, calls[1].key)
}

func TestEnsureWritesOnChangedValuesAndNewElements(t *testing.T) {
	h := newHarness(t)
	h.definition("board-status")
	reading := func(labels, comments string) answerFunc {
		return text(fmt.Sprintf(`{"labels":%s,"closed":false,"comments":%s}`, labels, comments))
	}
	h.serve("pro.get_issue_details", true, reading("[]", "[]"))
	h.serve("pro.update_issue_field", false, text("{}"))
	h.serve("klaus.post", false, text("{}"))
	h.startLanguage("board", "board-status")
	comments := `[{"id":"c1","author":"a","body":"hello","byPerson":true},{"id":"bot","byPerson":false}]`
	h.tools.answer("pro.get_issue_details", reading("[]", comments))
	h.clock.Step(time.Minute)
	h.reconcile("board")
	require.Equal(t, 1, h.tools.count("klaus.post"))
	h.restart()
	h.reconcile("board")
	require.Equal(t, 1, h.tools.count("klaus.post"))
	comments = comments[:len(comments)-1] + `,{"id":"c2","author":"b","body":"new","byPerson":true}]`
	h.tools.answer("pro.get_issue_details", reading(`["ready-for-review"]`, comments))
	h.clock.Step(time.Minute)
	h.reconcile("board")
	writes := h.tools.requests("pro.update_issue_field")
	require.Len(t, writes, 2)
	require.Equal(t, "In Progress", writes[0].args["value"])
	require.Equal(t, "In Review", writes[1].args["value"])
	require.Equal(t, 2, h.tools.count("klaus.post"))
	require.Equal(t, "REVIEWING", h.get("board").Status.State)
}

func TestUnknownAndMissingFieldHaveDifferentOutcomes(t *testing.T) {
	h := newHarness(t)
	h.definition("unknowns")
	h.serve("fixture.pr", true, func(int, map[string]any) (*mcp.CallToolResult, error) { return nil, errors.New("unavailable") })
	h.serve("fixture.issue", true, text(`{"closed":false}`))
	h.startLanguage("one", "unknowns")
	st := h.get("one").Status
	require.NotNil(t, st.Wait)
	require.Empty(t, st.Conditions)
	require.False(t, st.Ended)
	h.tools.answer("fixture.issue", text(`{"closed":true}`))
	h.clock.Step(time.Minute)
	h.reconcile("one")
	require.Equal(t, "withdrawn", h.get("one").Status.Outcome)
	h.tools.answer("fixture.pr", text(`{"open":true,"closed":false}`))
	h.tools.answer("fixture.issue", text(`{"closed":false}`))
	h.startLanguage("two", "unknowns")
	bug := condition(h.get("two").Status.Conditions, "Bug")
	require.NotNil(t, bug)
	require.Equal(t, "ExpressionError", bug.Reason)
	require.Contains(t, bug.Message, "pr.merged")
	require.Contains(t, bug.Message, "no such key")
}

func TestAlwaysCancelsFollowedTaskAndRunsCleanupOnce(t *testing.T) {
	h := newHarness(t)
	h.definition("interrupted")
	h.serve("pro.get_issue_details", true, text(`{"status":"Up Next"}`))
	h.serve("pro.unclaim_issue", false, text("{}"))
	h.serve("beekeeper.offer_task", false, text(`{"handle":"1"}`))
	h.serve("beekeeper.task", true, text(`{"ended":false,"state":"Running"}`))
	h.serve("beekeeper.cancel_task", false, text("{}"))
	h.startLanguage("working", "interrupted")
	st := h.get("working").Status
	require.NotNil(t, st.Wait, "%+v", st.Conditions)
	require.Equal(t, "finished", st.Wait.On)
	h.tools.answer("pro.get_issue_details", text(`{"status":"Backlog"}`))
	h.clock.Step(time.Minute)
	h.reconcile("working")
	h.restart()
	h.reconcile("working")
	st = h.get("working").Status
	require.Equal(t, "cancelled", st.Outcome)
	require.Equal(t, "moved back to Backlog", st.CancelReason)
	calls := h.tools.requests("beekeeper.cancel_task")
	require.Len(t, calls, 1)
	require.Equal(t, "1", calls[0].args["handle"])
	require.Equal(t, 1, h.tools.count("pro.unclaim_issue"))
	require.Equal(t, 1, h.tools.count("beekeeper.offer_task"))
}

func TestRuleRecordsInputsReadNamesAndRevision(t *testing.T) {
	h := newHarness(t)
	h.definition("bug-triage")
	h.serve("pro.get_issue_details", true, text(`{"title":"broken","labels":["outage"]}`))
	h.serve("pro.update_issue_field", false, text("{}"))
	h.startLanguage("bug", "bug-triage")
	require.Equal(t, "classified", h.get("bug").Status.Outcome)
	entries, err := h.memory.List(h.ctx, "uid-bug")
	require.NoError(t, err)
	for _, e := range entries {
		if e.Kind == history.KindDecided {
			require.Equal(t, "critical", e.Outcome)
			require.Contains(t, string(e.Arguments), `"seen":{"outageLabels":["outage","data-loss"]}`)
			require.Contains(t, string(e.Arguments), `"revision":1`)
			require.Contains(t, string(e.Arguments), `"title":"broken"`)
			return
		}
	}
	t.Fatal("missing decision history")
}

func TestAskFinalPollDefaultAndSharedEscalation(t *testing.T) {
	h := newHarness(t)
	h.definition("file-actions")
	h.definition("repo-ci")
	h.serve("klaus.create_decision", false, func(_ int, args map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(fmt.Sprintf(`{"decision":"%s"}`, args["to"])), nil
	})
	h.serve("klaus.decision", true, text(`{"state":"open"}`))
	h.startLanguage("bob", "file-actions")
	for _, name := range []string{"pr1", "pr2"} {
		h.createRun(name, "repo-ci", "fixture/"+name)
		run := h.get(name)
		run.Spec.Args = &ext.JSON{Raw: []byte(`{"repo":"example"}`)}
		require.NoError(t, h.client.Update(h.ctx, run))
		h.reconcile(name)
		require.Equal(t, "alice", h.get(name).Status.Wait.Ref)
	}
	calls := h.tools.requests("klaus.create_decision")
	require.Len(t, calls, 3)
	require.Equal(t, calls[1].key, calls[2].key)
	h.clock.Step(time.Hour)
	h.reconcile("bob")
	require.Equal(t, "filed", h.get("bob").Status.Outcome)
	require.Contains(t, h.rows("bob"), "answered:CONFIRMING:confirm")
	h.clock.Step(time.Hour)
	h.reconcile("pr1")
	h.reconcile("pr2")
	require.Equal(t, "team:bumblebee", h.get("pr1").Status.Wait.Party)
	calls = h.tools.requests("klaus.create_decision")
	require.Len(t, calls, 5)
	require.Equal(t, calls[3].key, calls[4].key)
	require.NotEqual(t, calls[1].key, calls[3].key)
	h.tools.answer("klaus.decision", text(`{"state":"answered","answer":"hold-merges","by":"carol"}`))
	h.clock.Step(time.Minute)
	h.reconcile("pr1")
	h.reconcile("pr2")
	require.Equal(t, "held", h.get("pr1").Status.Outcome)
	require.Equal(t, "held", h.get("pr2").Status.Outcome)
}

func TestFanOutTracksNewChildrenAndOnlyCancelsOnWithdrawal(t *testing.T) {
	h := newHarness(t)
	h.definition("fan-out")
	h.definition("fan-out-change")
	h.serve("fixture.item", true, text(`{"repos":["a","b"],"withdrawn":false}`))
	h.startLanguage("p", "fan-out")
	names := h.get("p").Status.Children["changes"]
	require.Len(t, names, 2)
	h.tools.answer("fixture.item", text(`{"repos":["a","b","c"],"withdrawn":false}`))
	h.restart()
	h.reconcile("p")
	names = h.get("p").Status.Children["changes"]
	require.Len(t, names, 3)
	for _, name := range names {
		child := h.get(name)
		child.UID = types.UID(name)
		require.NoError(t, h.client.Update(h.ctx, child))
		h.reconcile(name)
	}
	h.tools.answer("fixture.item", text(`{"repos":["a","b","c"],"withdrawn":true}`))
	h.clock.Step(time.Minute)
	h.reconcile("p")
	require.Equal(t, "cancelled", h.get("p").Status.Outcome)
	for _, name := range names {
		h.reconcile(name)
		require.Equal(t, "cancelled", h.get(name).Status.Outcome)
	}

	h.tools.answer("fixture.item", text(`{"repos":["x","y"],"withdrawn":false}`))
	h.startLanguage("other", "fan-out")
	names = h.get("other").Status.Children["changes"]
	require.Len(t, names, 2)
	h.tools.answer("fixture.check", func(_ int, args map[string]any) (*mcp.CallToolResult, error) {
		if args["subject"] == "fixture/other/x" {
			return mcp.NewToolResultText(`{"status":"done"}`), nil
		}
		return mcp.NewToolResultText(`{"status":"running"}`), nil
	})
	for _, name := range names {
		c := h.get(name)
		c.UID = types.UID(name)
		require.NoError(t, h.client.Update(h.ctx, c))
		h.reconcile(name)
	}
	h.reconcile("other")
	require.Equal(t, "first-change-done", h.get("other").Status.Outcome)
	require.False(t, h.get(names[1]).Status.Ended)
}
