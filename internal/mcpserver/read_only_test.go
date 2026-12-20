package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/client/filesystem"
)

const readOnlyMessage = "MCPServers are written through the platform's connector tools."

func toolNames(tools []api.ToolMetadata) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestReadOnlyHidesWriteTools(t *testing.T) {
	adapter := NewAdapterWithClient(filesystem.New(t.TempDir()), "default")
	require.ElementsMatch(t, []string{
		"mcpserver_list", "mcpserver_get", "mcpserver_validate", "mcpserver_detect",
		"mcpserver_create", "mcpserver_delete", "mcpserver_update", "mcpserver_connect", "mcpserver_set_approval",
	}, toolNames(adapter.GetTools()))

	adapter.SetReadOnly(readOnlyMessage)
	require.ElementsMatch(t, []string{
		"mcpserver_list", "mcpserver_get", "mcpserver_validate", "mcpserver_detect",
	}, toolNames(adapter.GetTools()))
}

func TestReadOnlyRefusesWriteTools(t *testing.T) {
	adapter := NewAdapterWithClient(filesystem.New(t.TempDir()), "default")
	_, isErr := call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"preset": "allow-all"}))
	require.False(t, isErr)

	adapter.SetReadOnly(readOnlyMessage)
	for _, tool := range []string{"mcpserver_create", "mcpserver_update", "mcpserver_connect", "mcpserver_set_approval", "mcpserver_delete"} {
		t.Run(tool, func(t *testing.T) {
			require.Equal(t, "core_"+tool+" is turned off on this installation. "+readOnlyMessage, resultText(t, adapter.RefusedTool(tool)))
			text, isErr := call(t, adapter, tool, map[string]interface{}{"name": "kagi-search", "preset": "ask-all", "description": "changed"})
			require.True(t, isErr)
			require.Equal(t, "core_"+tool+" is turned off on this installation. "+readOnlyMessage, text)
		})
	}

	info, err := adapter.GetMCPServer(t.Context(), "kagi-search")
	require.NoError(t, err)
	require.Equal(t, &api.MCPServerApproval{Rule: "Allow"}, info.Approval)

	for _, tool := range []string{"mcpserver_list", "mcpserver_get"} {
		require.Nil(t, adapter.RefusedTool(tool), tool)
		_, isErr := call(t, adapter, tool, map[string]interface{}{"name": "kagi-search"})
		require.False(t, isErr, tool)
	}
}

func TestNotReadOnlyRefusesNothing(t *testing.T) {
	adapter := NewAdapterWithClient(filesystem.New(t.TempDir()), "default")
	for _, tool := range adapter.GetTools() {
		require.Nil(t, adapter.RefusedTool(tool.Name), tool.Name)
	}
}
