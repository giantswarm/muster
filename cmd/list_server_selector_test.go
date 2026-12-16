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
		unavailableConnectorLookup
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
				case unavailableConnectorLookup:
					result := mcp.NewToolResultError("unable to list MCP server definitions")
					result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/server-lookup-unavailable": true})
					return result, nil
				}
				result := mcp.NewToolResultText("Server: " + key)
				result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/resolved-server": key})
				return result, nil
			case "ambiguous":
				return mcp.NewToolResultError("server \"ambiguous\" is ambiguous; use one of these server keys: public-agents/ambiguous, shared-agents/ambiguous"), nil
			default:
				ordinaryLists.Add(1)
				items := []map[string]string{
					{"name": "x_chat_channels", "server": key},
					{"name": "x_org-a_slack_search", "server": "org-a/slack"},
					{"name": "core_service_list", "kind": "core"},
					{"name": "workflow_example", "kind": "workflow"},
				}
				switch connectors.Load() {
				case localConnector:
					items = append(items, map[string]string{"name": "x_local_health", "kind": "tool", "server": "core"},
						map[string]string{"name": "x_local_trigger", "kind": "tool", "server": "workflow"})
				case platformConnector:
					items = append(items, map[string]string{"name": "x_platform_health", "server": platformCore},
						map[string]string{"name": "x_platform_trigger", "server": platformWorkflow})
				}
				data, err := json.Marshal(map[string]any{"tools": items})
				return mcp.NewToolResultText(string(data)), err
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

	type listing struct{ Name, Server string }
	for _, tc := range []struct {
		name, selector string
		connectors     int32
		want           []listing
	}{
		{"bare", "slack", noConnector, []listing{{"x_chat_channels", key}}},
		{"legacy spelling", "x_SLACK", noConnector, []listing{{"x_chat_channels", key}}},
		{"full key", key, noConnector, []listing{{"x_chat_channels", key}}},
		{"core with local connector", "core", localConnector, []listing{{"core_service_list", "core"}, {"x_local_health", "core"}}},
		{"core with platform connector", "core", platformConnector, []listing{{"core_service_list", "core"}, {"x_platform_health", platformCore}}},
		{"core alone", "core", noConnector, []listing{{"core_service_list", "core"}}},
		{"core with unavailable lookup", "core", unavailableConnectorLookup, []listing{{"core_service_list", "core"}}},
		{"core connector only", platformCore, platformConnector, []listing{{"x_platform_health", platformCore}}},
		{"workflow with local connector", "workflow", localConnector, []listing{{"workflow_example", "workflow"}, {"x_local_trigger", "workflow"}}},
		{"workflow with platform connector", "workflow", platformConnector, []listing{{"workflow_example", "workflow"}, {"x_platform_trigger", platformWorkflow}}},
		{"workflow alone", "workflow", noConnector, []listing{{"workflow_example", "workflow"}}},
		{"workflow with unavailable lookup", "workflow", unavailableConnectorLookup, []listing{{"workflow_example", "workflow"}}},
		{"workflow connector only", platformWorkflow, platformConnector, []listing{{"x_platform_trigger", platformWorkflow}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connectors.Store(tc.connectors)
			listServer = tc.selector
			var err error
			out := captureStdout(t, func() { err = runList(cmd, []string{"tool"}) })
			require.NoError(t, err)
			var tools []listing
			require.NoError(t, json.Unmarshal([]byte(out), &tools))
			assert.ElementsMatch(t, tc.want, tools)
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
