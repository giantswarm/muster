package cmd

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync/atomic"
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
	var ordinaryLists atomic.Int32
	var connectors atomic.Int32
	const (
		noConnector int32 = iota
		localConnector
		platformConnector
	)
	server := mcpserver.NewMCPServer("list fixture", "test", mcpserver.WithResourceCapabilities(false, false), mcpserver.WithPromptCapabilities(false))
	server.AddTool(mcp.NewTool("list_tools", mcp.WithString("resolve_server")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			switch req.GetArguments()["resolve_server"] {
			case "slack":
				result := mcp.NewToolResultText("Server: " + key)
				result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/resolved-server": key})
				return result, nil
			case "core", "workflow":
				key := req.GetArguments()["resolve_server"].(string)
				switch connectors.Load() {
				case noConnector:
					return mcp.NewToolResultText("Server not found"), nil
				case platformConnector:
					key = "public-agents/" + key
				}
				result := mcp.NewToolResultText("Server: " + key)
				result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/resolved-server": key})
				return result, nil
			case "ambiguous":
				return mcp.NewToolResultError("server \"ambiguous\" is ambiguous; use one of these server keys: public-agents/ambiguous, shared-agents/ambiguous"), nil
			default:
				ordinaryLists.Add(1)
				return mcp.NewToolResultText(`{"tools":[
					{"name":"x_chat_channels","server":"public-agents/slack"},
					{"name":"x_org-a_slack_search","server":"org-a/slack"},
					{"name":"core_service_list","kind":"core"},
					{"name":"x_local_health","kind":"tool","server":"core"},
					{"name":"x_platform_health","server":"public-agents/core"},
					{"name":"workflow_example","kind":"workflow"},
					{"name":"x_local_trigger","kind":"tool","server":"workflow"},
					{"name":"x_platform_trigger","server":"public-agents/workflow"}
				]}`), nil
			}
		})
	server.AddTool(mcp.NewTool("list_resources"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(`[{"uri":"slack://guide","server":"public-agents/slack"},{"uri":"slack://notes","server":"org-a/slack"}]`), nil
	})
	server.AddTool(mcp.NewTool("list_prompts"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(`[{"name":"x_slack_triage","server":"public-agents/slack"},{"name":"x_org-a_slack_triage","server":"org-a/slack"}]`), nil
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

	for _, tc := range []struct {
		selector, tool, server string
		connectors             int32
	}{
		{"slack", "x_chat_channels", key, noConnector},
		{"x_SLACK", "x_chat_channels", key, noConnector},
		{key, "x_chat_channels", key, noConnector},
		{"core", "x_local_health", "core", localConnector},
		{"core", "x_platform_health", platformCore, platformConnector},
		{"core", "core_service_list", "core", noConnector},
		{platformCore, "x_platform_health", platformCore, platformConnector},
		{"workflow", "x_local_trigger", "workflow", localConnector},
		{"workflow", "x_platform_trigger", platformWorkflow, platformConnector},
		{"workflow", "workflow_example", "workflow", noConnector},
		{platformWorkflow, "x_platform_trigger", platformWorkflow, platformConnector},
	} {
		t.Run(tc.selector+"/"+tc.tool, func(t *testing.T) {
			connectors.Store(tc.connectors)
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
	before := ordinaryLists.Load()
	err := runList(cmd, []string{"tool"})
	require.ErrorContains(t, err, "public-agents/ambiguous")
	require.ErrorContains(t, err, "shared-agents/ambiguous")
	assert.Equal(t, before, ordinaryLists.Load(), "ambiguous selectors stop before fetching the catalogue")

	listServer = "slack"
	for _, tc := range []struct{ kind, field, value string }{
		{"resource", "uri", "slack://guide"},
		{"prompt", "name", "x_slack_triage"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			out := captureStdout(t, func() { err = runList(cmd, []string{tc.kind}) })
			require.NoError(t, err)
			var items []map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &items))
			require.Len(t, items, 1)
			assert.Equal(t, tc.value, items[0][tc.field])
			assert.Equal(t, key, items[0]["server"])
		})
	}
}
