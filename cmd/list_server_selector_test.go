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
	server := mcpserver.NewMCPServer("list fixture", "test")
	server.AddTool(mcp.NewTool("list_tools", mcp.WithString("resolve_server")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			switch req.GetArguments()["resolve_server"] {
			case "slack":
				result := mcp.NewToolResultText("Server: " + key)
				result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/resolved-server": key})
				return result, nil
			case "ambiguous":
				return mcp.NewToolResultError("server \"ambiguous\" is ambiguous; use one of these server keys: public-agents/ambiguous, shared-agents/ambiguous"), nil
			default:
				return mcp.NewToolResultText(`{"tools":[{"name":"x_chat_channels","server":"public-agents/slack"},{"name":"x_org-a_slack_search","server":"org-a/slack"}]}`), nil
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

	for _, selector := range []string{"slack", "x_SLACK", key} {
		t.Run(selector, func(t *testing.T) {
			listServer = selector
			var err error
			out := captureStdout(t, func() { err = runList(cmd, []string{"tool"}) })
			require.NoError(t, err)
			var tools []struct{ Name, Server string }
			require.NoError(t, json.Unmarshal([]byte(out), &tools))
			require.Len(t, tools, 1)
			assert.Equal(t, "x_chat_channels", tools[0].Name)
			assert.Equal(t, key, tools[0].Server)
		})
	}

	listServer = "ambiguous"
	err := runList(cmd, []string{"tool"})
	require.ErrorContains(t, err, "public-agents/ambiguous")
	require.ErrorContains(t, err, "shared-agents/ambiguous")
}
