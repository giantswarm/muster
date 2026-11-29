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
	api.RegisterServerToolResolver(stubResolver{"muster.list_runs": {Exposed: "core_" + api.ProcedureRunList, ReadOnly: true}})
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
