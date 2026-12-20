package aggregator

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// refusingManager refuses core_mcpserver_set_approval, as a read-only
// MCPServer adapter does.
type refusingManager struct {
	*stubMCPServerManager
}

func (refusingManager) RefusedTool(toolName string) *api.CallToolResult {
	if toolName != "mcpserver_set_approval" {
		return nil
	}
	return &api.CallToolResult{Content: []interface{}{"turned off here"}, IsError: true}
}

// A refused core tool answers before the approval gate: an agent's call of a
// floor asks nobody.
func TestRefusedCoreToolSkipsTheGate(t *testing.T) {
	rig := newGateRig(t)
	stub := api.GetMCPServerManager().(*stubMCPServerManager)
	api.RegisterMCPServerManager(refusingManager{stubMCPServerManager: stub})
	t.Cleanup(func() { api.RegisterMCPServerManager(stub) })

	agent := api.WithSessionID(rig.ctx, api.ActorSessionPrefix+"session-1")
	result, err := rig.server.CallToolInternal(agent, "core_mcpserver_set_approval", map[string]any{"name": "github", "preset": "ask-all"})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	require.Equal(t, "turned off here", text.Text)
}

func TestServedCoreToolIsNotRefused(t *testing.T) {
	newGateRig(t)
	stub := api.GetMCPServerManager().(*stubMCPServerManager)
	api.RegisterMCPServerManager(refusingManager{stubMCPServerManager: stub})
	t.Cleanup(func() { api.RegisterMCPServerManager(stub) })

	require.Nil(t, refusedCoreTool("core_mcpserver_list"))
	require.Nil(t, refusedCoreTool("core_workflow_set_approval"))
	require.NotNil(t, refusedCoreTool("core_mcpserver_set_approval"))
}
