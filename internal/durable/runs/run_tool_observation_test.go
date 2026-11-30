package runs

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

type runToolAggregator struct {
	api.AggregatorHandler
	provider *RunTools
}

func (a runToolAggregator) CallToolInternal(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	res, err := a.provider.ExecuteTool(ctx, strings.TrimPrefix(name, "core_"), args)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{StructuredContent: res.StructuredContent}, nil
}

func TestRunToolDependencyObservation(t *testing.T) {
	h := newHarness(t)
	resolver, agg := api.GetServerToolResolver(), api.GetAggregator()
	t.Cleanup(func() { api.RegisterServerToolResolver(resolver); api.RegisterAggregator(agg) })
	api.RegisterServerToolResolver(stubResolver{ns + "/muster.list_runs": {Exposed: "core_" + api.ProcedureRunList, ReadOnly: true, Builtin: true}})
	api.RegisterAggregator(runToolAggregator{provider: runToolProvider(h, false)})
	h.c.cfg.Tools = APITools{}
	h.applyProcedure("sdlc-change", 1, `
start: MERGED
states: {MERGED: {transitions: [{end: done}]}}
`)
	h.applyProcedure("dependent", 1, `
start: WAIT
states:
  WAIT:
    steps:
      - id: deps
        observe: muster.list_runs
        args: {workflow: sdlc-change, subjects: ["board/a"]}
        waitUntil: deps.items.all(d, 'MERGED' in d.visited)
        deadline: 1d
        atDeadline: pass
    transitions: [{end: done}]
`)
	h.createRun("reader", "dependent", "board/b")
	h.reconcile("reader")
	require.False(t, h.get("reader").Status.Ended, "an absent dependency cannot satisfy all()")
	h.createRun("sibling", "sdlc-change", "board/a")
	h.reconcile("sibling")
	h.clock.Step(time.Minute)
	h.reconcile("reader")
	require.Equal(t, "done", h.get("reader").Status.Outcome)
}

// The SDLC fixture reads its predecessors from the operator form: every run
// of the Procedure, oldest first, the latest of each subject owning its
// verdict through subject, ended and visited.
func TestRunToolPredecessorObservation(t *testing.T) {
	h := newHarness(t)
	resolver, agg := api.GetServerToolResolver(), api.GetAggregator()
	t.Cleanup(func() { api.RegisterServerToolResolver(resolver); api.RegisterAggregator(agg) })
	api.RegisterServerToolResolver(stubResolver{ns + "/muster.list_runs": {Exposed: "core_" + api.ProcedureRunList, ReadOnly: true, Builtin: true}})
	api.RegisterAggregator(runToolAggregator{provider: runToolProvider(h, false)})
	h.c.cfg.Tools = APITools{}
	h.applyProcedure("sdlc-change", 1, `
start: OPEN
states:
  OPEN: {transitions: [{when: input.merge, to: MERGED}, {end: abandoned}]}
  MERGED: {transitions: [{end: done}]}
`)
	h.applyProcedure("dependent", 1, `
start: WAIT
let:
  predecessors: >-
    ${ size(input.after) == 0 || deps == null ? [] :
       input.after.map(a, deps.runs.filter(d, d.subject == a))
         .filter(history, size(history) > 0).map(history, history[size(history) - 1]) }
  dependencyFailed: ${ predecessors.exists(d, d.ended && !('MERGED' in d.visited)) }
states:
  WAIT:
    steps:
      - id: deps
        waitUntil: >-
          dependencyFailed ||
          (size(predecessors) == size(input.after) && predecessors.all(d, 'MERGED' in d.visited))
        observe: muster.list_runs
        args: {procedure: sdlc-change}
        deadline: 1d
        atDeadline: pass
    transitions: [{when: dependencyFailed, end: failed}, {end: done}]
`)
	starter := runToolProvider(h, true)
	start := func(procedure, subject string, args map[string]any) string {
		r, err := starter.ExecuteTool(h.ctx, api.ProcedureRunStart, map[string]any{"procedure": procedure, "subject": subject, "args": args})
		require.NoError(t, err)
		h.clock.Step(time.Millisecond)
		return r.StructuredContent.(map[string]any)["run"].(string)
	}
	reader := start("dependent", "board/b", map[string]any{"after": []any{"board/a"}})
	h.reconcile(reader)
	require.False(t, h.get(reader).Status.Ended, "a missing predecessor cannot satisfy the wait")
	first := start("sdlc-change", "board/a", map[string]any{"merge": false})
	h.reconcile(first)
	require.Equal(t, "abandoned", h.get(first).Status.Outcome)
	successor := start("sdlc-change", "board/a", map[string]any{"merge": true})
	h.reconcile(successor)
	require.Equal(t, "done", h.get(successor).Status.Outcome)
	h.clock.Step(time.Minute)
	h.reconcile(reader)
	require.Equal(t, "done", h.get(reader).Status.Outcome, "the successor, not the abandoned run, owns the verdict")
}

// In an organization's namespace the dependency read is made as the
// organization's principal and lists that namespace's runs only: a sibling
// of the same Procedure and subject in muster's namespace does not satisfy
// it.
func TestRunToolDependencyObservationInAnOrganization(t *testing.T) {
	h := newHarness(t)
	resolver, agg, principals := api.GetServerToolResolver(), api.GetAggregator(), api.GetOrganizationPrincipals()
	t.Cleanup(func() {
		api.RegisterServerToolResolver(resolver)
		api.RegisterAggregator(agg)
		api.RegisterOrganizationPrincipals(principals)
	})
	api.RegisterOrganizationPrincipals(&testPrincipals{p: orgPrincipal("org-a")})
	api.RegisterServerToolResolver(stubResolver{"org-a/muster.list_runs": {Exposed: "core_" + api.ProcedureRunList, ReadOnly: true, Builtin: true}})
	var listedAs []string
	provider := runToolProvider(h, false)
	api.RegisterAggregator(listingAggregator{runToolAggregator{provider: provider}, &listedAs})
	h.c.cfg.Tools = APITools{}
	merged := "start: MERGED\nstates: {MERGED: {transitions: [{end: done}]}}\n"
	h.applyProcedure("sdlc-change", 1, merged)
	h.applyProcedureIn("org-a", "sdlc-change", 1, merged)
	h.applyProcedureIn("org-a", "dependent", 1, `
start: WAIT
states:
  WAIT:
    steps:
      - id: deps
        observe: muster.list_runs
        args: {workflow: sdlc-change, subjects: ["board/a"]}
        waitUntil: deps.items.all(d, 'MERGED' in d.visited)
        deadline: 1d
        atDeadline: pass
    transitions: [{end: done}]
`)
	h.createRunIn("org-a", "reader", "dependent", "board/b")
	h.reconcileIn("org-a", "reader")
	h.createRun("sibling", "sdlc-change", "board/a")
	h.reconcile("sibling")
	h.clock.Step(time.Minute)
	h.reconcileIn("org-a", "reader")
	require.False(t, h.getIn("org-a", "reader").Status.Ended, "muster's namespace's runs are not the organization's")
	h.createRunIn("org-a", "sibling", "sdlc-change", "board/a")
	h.reconcileIn("org-a", "sibling")
	h.clock.Step(time.Minute)
	h.reconcileIn("org-a", "reader")
	require.Equal(t, "done", h.getIn("org-a", "reader").Status.Outcome)
	require.NotEmpty(t, listedAs)
	for _, as := range listedAs {
		require.Equal(t, "client:org-a-principal", as, "the read is the organization principal's")
	}
}

type listingAggregator struct {
	runToolAggregator
	as *[]string
}

func (a listingAggregator) CallToolInternal(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	p, _ := api.OrganizationPrincipalFromContext(ctx)
	*a.as = append(*a.as, p.Subject())
	return a.runToolAggregator.CallToolInternal(ctx, name, args)
}
