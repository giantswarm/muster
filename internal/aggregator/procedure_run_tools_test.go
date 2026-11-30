package aggregator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

type runListProvider struct{}

func (runListProvider) GetTools() []api.ToolMetadata {
	return []api.ToolMetadata{{Name: api.ProcedureRunList, Annotations: api.ReadOnlyAnnotations()}}
}
func (runListProvider) ExecuteTool(_ context.Context, name string, args map[string]any) (*api.CallToolResult, error) {
	return &api.CallToolResult{StructuredContent: map[string]any{"tool": name, "workflow": args["workflow"]}}, nil
}

func TestCoreProcedureRunTools(t *testing.T) {
	old := api.GetProcedureRunTools()
	t.Cleanup(func() { api.RegisterProcedureRunTools(old) })
	api.RegisterProcedureRunTools(runListProvider{})
	a := bareAggregator()
	tools, _ := a.buildCoreTools()
	var found bool
	for _, tool := range tools {
		if tool.Name == "core_procedure_run_list" {
			found = true
			require.True(t, *tool.Annotations.ReadOnlyHint)
		}
	}
	require.True(t, found)
	resolved, ok := a.ResolveServerTool("", "muster", "list_runs")
	require.True(t, ok)
	require.Equal(t, api.ServerTool{Exposed: "core_procedure_run_list", ReadOnly: true, Builtin: true}, resolved)
	inOrganization, ok := a.ResolveServerTool("org-a", "muster", "list_runs")
	require.True(t, ok, "every namespace's runs read the core list tool")
	require.Equal(t, resolved, inOrganization)
	res, err := a.CallToolInternal(t.Context(), resolved.Exposed, map[string]any{"workflow": "sdlc-change"})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"tool": api.ProcedureRunList, "workflow": "sdlc-change"}, res.StructuredContent)
	p := api.OrganizationPrincipal{Organization: "a", Namespace: "org-a", ClientID: "client-a"}
	for _, name := range []string{api.ProcedureRunList, api.ProcedureRunGet, api.ProcedureRunStart, api.ProcedureRunCancel} {
		require.NoError(t, principalCoreRefusal(p, "core_"+name))
	}
	require.Error(t, principalCoreRefusal(p, "core_"+api.ProcedureRunSignal))
	api.RegisterProcedureRunTools(nil)
	_, ok = a.ResolveServerTool("", "muster", "list_runs")
	require.False(t, ok)
	_, err = a.CallToolInternal(t.Context(), "core_procedure_run_list", nil)
	require.ErrorContains(t, err, "unavailable")
}
