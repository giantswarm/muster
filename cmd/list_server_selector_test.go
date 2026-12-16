package cmd

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/cli"
)

func TestListToolResolvesPlatformServerSelector(t *testing.T) {
	const key = "public-agents/slack"
	const platformCore = "public-agents/core"
	const platformWorkflow = "public-agents/workflow"
	server := mcpserver.NewMCPServer("list fixture", "test")
	server.AddTool(mcp.NewTool("list_tools", mcp.WithString("resolve_server")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			switch req.GetArguments()["resolve_server"] {
			case "slack":
				result := mcp.NewToolResultText("Server: " + key)
				result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/resolved-server": key})
				return result, nil
			case "core", "workflow":
				key := "public-agents/" + req.GetArguments()["resolve_server"].(string)
				result := mcp.NewToolResultText("Server: " + key)
				result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/resolved-server": key})
				return result, nil
			case "ambiguous":
				return mcp.NewToolResultError("server \"ambiguous\" is ambiguous; use one of these server keys: public-agents/ambiguous, shared-agents/ambiguous"), nil
			default:
				return mcp.NewToolResultText(`{"tools":[{"name":"x_chat_channels","server":"public-agents/slack"},{"name":"x_org-a_slack_search","server":"org-a/slack"},{"name":"core_service_list","kind":"core"},{"name":"x_platform_health","server":"public-agents/core"},{"name":"workflow_example","kind":"workflow"},{"name":"x_platform_trigger","server":"public-agents/workflow"}]}`), nil
			}
		})
	httpServer := httptest.NewServer(mcpserver.NewStreamableHTTPServer(server))
	t.Cleanup(httpServer.Close)

	previousFlags, previousServer, previousFilter, previousDescription := listFlags, listServer, listFilter, listDescription
	t.Cleanup(func() {
		listFlags, listServer, listFilter, listDescription = previousFlags, previousServer, previousFilter, previousDescription
	})
	listFlags = cli.CommandFlags{Endpoint: httpServer.URL + "/mcp", OutputFormat: "json", Quiet: true}
	listFilter, listDescription = "", ""
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())

	for _, tc := range []struct{ selector, tool, server string }{
		{"slack", "x_chat_channels", key},
		{"x_SLACK", "x_chat_channels", key},
		{key, "x_chat_channels", key},
		{"core", "core_service_list", "core"},
		{platformCore, "x_platform_health", platformCore},
		{"workflow", "workflow_example", "workflow"},
		{platformWorkflow, "x_platform_trigger", platformWorkflow},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			listServer = tc.selector
			var err error
			out := captureStdout(t, func() { err = runList(cmd, []string{"tool"}) })
			require.NoError(t, err)
			var tools []struct{ Name, Server string }
			require.NoError(t, json.Unmarshal([]byte(out), &tools))
			require.Len(t, tools, 1)
			assert.Equal(t, tc.tool, tools[0].Name)
			assert.Equal(t, tc.server, tools[0].Server)
		})
	}

	listServer = "ambiguous"
	err := runList(cmd, []string{"tool"})
	require.ErrorContains(t, err, "public-agents/ambiguous")
	require.ErrorContains(t, err, "shared-agents/ambiguous")
}
