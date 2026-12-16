package cmd

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/agent"
)

func TestCLIAuthStatusResolvesPlatformServerKey(t *testing.T) {
	const key = "public-agents/slack"
	server := mcpserver.NewMCPServer("auth fixture", "test")
	server.AddResource(mcp.NewResource("auth://status", "authentication status"),
		func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{mcp.TextResourceContents{
				URI: req.Params.URI, Text: `{"servers":[{"name":"public-agents/slack","status":"connected"}]}`,
			}}, nil
		})
	server.AddTool(mcp.NewTool("list_tools", mcp.WithString("resolve_server")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if req.GetArguments()["resolve_server"] == "slack" {
				result := mcp.NewToolResultText("Server: " + key)
				result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/resolved-server": key})
				return result, nil
			}
			return mcp.NewToolResultText(`{"tools":[]}`), nil
		})
	httpServer := httptest.NewServer(mcpserver.NewStreamableHTTPServer(server))
	t.Cleanup(httpServer.Close)
	client := agent.NewClient(httpServer.URL+"/mcp", agent.NewDevNullLogger(), agent.TransportStreamableHTTP)
	require.NoError(t, client.Connect(t.Context()))
	t.Cleanup(func() { _ = client.Close() })

	for _, selector := range []string{"slack", key} {
		status, err := readAuthStatus(t.Context(), client, selector)
		require.NoError(t, err)
		require.Len(t, status.Servers, 1)
		assert.Equal(t, key, status.Servers[0].Name)
	}
	_, err := readAuthStatus(t.Context(), client, "unknown")
	require.ErrorContains(t, err, "server 'unknown' not found")
}
