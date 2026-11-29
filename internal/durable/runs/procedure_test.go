package runs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// emptyRevisions is a RevisionStore that holds nothing.
type emptyRevisions struct{}

func (emptyRevisions) Put(context.Context, StoredRevision) error { return nil }
func (emptyRevisions) Get(context.Context, string, int64) (StoredRevision, bool, error) {
	return StoredRevision{}, false, nil
}

func condition(conds []metav1.Condition, typ string) *metav1.Condition {
	return meta.FindStatusCondition(conds, typ)
}

func TestARunStaysOnItsRevisionAndNewRunsGetTheCurrentOne(t *testing.T) {
	h := newHarness(t)
	p := h.applyProcedure("p", 1, specD)
	assert.Equal(t, int64(1), p.Status.CurrentRevision)
	assert.Equal(t, int64(1), p.Status.ObservedGeneration)
	accepted := condition(p.Status.Conditions, ConditionAccepted)
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
	assert.Equal(t, t0, accepted.LastTransitionTime.UTC(), "conditions are timed on muster's clock")
	assert.Equal(t, []musterv1alpha1.ProcedureRevisionStatus{{Generation: 1}}, p.Status.Revisions,
		"the current revision is listed without open runs")

	h.createRun("old", "p", "fixture/old")
	h.reconcile("old")
	p = h.applyProcedure("p", 2, "description: second\n"+specD)
	assert.Equal(t, int64(2), p.Status.CurrentRevision)
	assert.Equal(t, []string{"old"}, h.drain(), "an accepted revision reconciles the open runs")
	assert.Equal(t, int64(1), h.get("old").Status.Revision.Generation, "a revision that doesn't map it leaves the run where it is")

	h.createRun("new", "p", "fixture/new")
	h.reconcile("new")
	assert.Equal(t, int64(2), h.get("new").Status.Revision.Generation)
	require.NoError(t, h.c.ReconcileProcedure(h.ctx, key("p")))
	assert.Equal(t, []musterv1alpha1.ProcedureRevisionStatus{{Generation: 1, OpenRuns: 1}, {Generation: 2, OpenRuns: 1}},
		h.procedure("p").Status.Revisions)

	h.tools.answer("fixture.check", func(_ int, args map[string]any) (*mcp.CallToolResult, error) {
		if args["subject"] == "fixture/old" {
			return mcp.NewToolResultText(`{"status":"done"}`), nil
		}
		return mcp.NewToolResultText(`{"status":"running"}`), nil
	})
	h.clock.Step(time.Minute)
	assert.ElementsMatch(t, []string{"old", "new"}, h.drain())
	assert.Equal(t, "done", h.get("old").Status.Outcome)
	require.NoError(t, h.c.ReconcileProcedure(h.ctx, key("p")))
	assert.Equal(t, []musterv1alpha1.ProcedureRevisionStatus{{Generation: 2, OpenRuns: 1}}, h.procedure("p").Status.Revisions,
		"a revision no open run uses is dropped")
	rv := h.procedure("p").ResourceVersion
	require.NoError(t, h.c.ReconcileProcedure(h.ctx, key("p")))
	assert.Equal(t, rv, h.procedure("p").ResourceVersion, "an unchanged status is not written")
}

func TestAMigrationMustMapEveryOccupiedState(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("renamed", 1, specD)
	h.createRun("renamed-r1", "renamed", "fixture/r1")
	h.reconcile("renamed-r1")

	p := h.applyProcedure("renamed", 2, renamed(""))
	assert.Equal(t, int64(2), p.Status.CurrentRevision)
	h.drain()
	assert.Equal(t, int64(1), h.get("renamed-r1").Status.Revision.Generation)

	p = h.applyProcedure("renamed", 3, renamed("migrate: [ {fromGeneration: 1, states: {ESCALATED: ESCALATED}} ]"))
	assert.Equal(t, int64(2), p.Status.CurrentRevision, "a refused revision leaves the current one")
	assert.Equal(t, int64(3), p.Status.ObservedGeneration)
	refused := condition(p.Status.Conditions, ConditionMigrationRefused)
	require.NotNil(t, refused)
	assert.Equal(t, metav1.ConditionTrue, refused.Status)
	assert.Equal(t, ReasonUnmappedState, refused.Reason)
	assert.Contains(t, refused.Message, "renamed-r1")
	assert.Contains(t, refused.Message, "WAITING")
	assert.Empty(t, h.drain(), "a refused revision moves no run")

	p = h.applyProcedure("renamed", 4, renamed("migrate: [ {fromGeneration: 1, states: {WAITING: CHECKING, ESCALATED: ESCALATED}} ]"))
	assert.Equal(t, int64(4), p.Status.CurrentRevision)
	assert.Nil(t, condition(p.Status.Conditions, ConditionMigrationRefused))
	assert.Equal(t, []string{"renamed-r1"}, h.drain())
	run := h.get("renamed-r1")
	assert.Equal(t, "CHECKING", run.Status.State)
	assert.Equal(t, int64(4), run.Status.Revision.Generation)
	assert.Equal(t, t0, run.Status.Wait.Since.UTC(), "the same wait goes on")
	assert.Equal(t, "entered:WAITING:,observed:WAITING:check,migrated:CHECKING:", h.rows("renamed-r1"))
	entries, err := h.memory.List(h.ctx, "uid-renamed-r1")
	require.NoError(t, err)
	assert.Equal(t, "4", entries[2].Revision)

	require.NoError(t, h.c.ReconcileProcedure(h.ctx, key("renamed")))
	assert.Equal(t, []musterv1alpha1.ProcedureRevisionStatus{{Generation: 4, OpenRuns: 1}}, h.procedure("renamed").Status.Revisions)
}

func TestARefusedDefinitionBlocksNewRunsUntilOneIsAccepted(t *testing.T) {
	h := newHarness(t)
	p := h.applyProcedure("bad", 1, "start: A\nstates:\n  A: { transitions: [ {when: 'unknown_var', end: x} ] }")
	assert.Zero(t, p.Status.CurrentRevision)
	refused := condition(p.Status.Conditions, ConditionDefinitionRefused)
	require.NotNil(t, refused)
	assert.Equal(t, metav1.ConditionTrue, refused.Status)
	assert.Equal(t, "UndeclaredReference", refused.Reason)
	assert.Contains(t, refused.Message, "states.A.transitions.0.when")
	assert.Equal(t, int64(1), refused.ObservedGeneration)
	assert.Nil(t, condition(p.Status.Conditions, ConditionAccepted))

	h.createRun("bad-1", "bad", "fixture/1")
	assert.Equal(t, RequeueNone, h.reconcile("bad-1"))
	run := h.get("bad-1")
	blocked := condition(run.Status.Conditions, ConditionBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, ReasonNoRevision, blocked.Reason)
	assert.Nil(t, run.Status.Revision)
	h.reconcile("bad-1")
	assert.Equal(t, run.ResourceVersion, h.get("bad-1").ResourceVersion, "an unchanged condition is not written again")

	p = h.applyProcedure("bad", 2, "start: A\nstates:\n  A: { transitions: [ {end: fine} ] }")
	assert.Equal(t, int64(2), p.Status.CurrentRevision)
	assert.Nil(t, condition(p.Status.Conditions, ConditionDefinitionRefused))
	assert.Equal(t, []string{"bad-1"}, h.drain())
	run = h.get("bad-1")
	assert.Equal(t, "fine", run.Status.Outcome)
	assert.Nil(t, condition(run.Status.Conditions, ConditionBlocked))
}

func TestARunWithoutItsProcedureOrRevisionIsBlocked(t *testing.T) {
	h := newHarness(t)
	h.createRun("orphan", "missing", "fixture/1")
	h.reconcile("orphan")
	assert.Equal(t, ReasonProcedureNotFound, condition(h.get("orphan").Status.Conditions, ConditionBlocked).Reason)

	h.applyProcedure("p", 1, specD)
	h.createRun("forgotten", "p", "fixture/1")
	h.reconcile("forgotten")
	h.restart()
	h.c.cfg.Revisions = emptyRevisions{} // a store that lost the revision
	h.reconcile("forgotten")
	run := h.get("forgotten")
	assert.Equal(t, ReasonRevisionNotFound, condition(run.Status.Conditions, ConditionBlocked).Reason)
	assert.Equal(t, "WAITING", run.Status.State)

	h.c.cfg.Revisions = HistoryRevisions{Store: h.memory}
	require.NoError(t, h.c.ReconcileProcedure(h.ctx, key("p")), "the current revision is stored again")
	assert.Equal(t, []string{"forgotten"}, h.drain(), "a blocked run is reconciled with its Procedure")
	assert.Nil(t, condition(h.get("forgotten").Status.Conditions, ConditionBlocked))
}

func TestAClosedFenceWritesNoProcedure(t *testing.T) {
	h := newHarness(t)
	h.fence.set(errors.New("fenced"))
	p := h.applyProcedure("p", 1, specD)
	assert.Zero(t, p.Status.CurrentRevision)
	assert.Empty(t, p.Status.Conditions)
}

func TestReconcilingOutsideTheNamespaceOrAGoneObjectDoesNothing(t *testing.T) {
	h := newHarness(t)
	other := key("p")
	other.Namespace = "org-a"
	require.NoError(t, h.c.ReconcileProcedure(h.ctx, other))
	req, err := h.c.ReconcileRun(h.ctx, other)
	require.NoError(t, err)
	assert.Equal(t, RequeueNone, req)
	require.NoError(t, h.c.ReconcileProcedure(h.ctx, key("gone")))
	assert.Equal(t, RequeueNone, h.reconcile("gone"))
}
