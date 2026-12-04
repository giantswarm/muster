package aggregator

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
	"github.com/giantswarm/muster/v5/internal/metatools"
)

func TestCallToolRelaysResultMetaOverHTTP(t *testing.T) {
	backend := server.NewMCPServer("backend", "test")
	backend.AddTool(mcp.NewTool("poll"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result := mcp.NewToolResultText("pending")
		result.Meta = mcp.NewMetaFromMap(map[string]any{"nextPollMs": 1500, metatools.MetaKeyDispatchedTool: "backend-value"})
		return result, nil
	})
	backendHTTP := httptest.NewServer(server.NewStreamableHTTPServer(backend))
	t.Cleanup(backendHTTP.Close)
	downstream := internalmcp.NewStreamableHTTPClientWithHeaders(backendHTTP.URL, nil)
	t.Cleanup(func() { _ = downstream.Close() })
	aggregator, err := NewAggregatorServer(t.Context(), AggregatorConfig{Host: "localhost", Port: 0, MusterPrefix: "x"}, nil)
	require.NoError(t, err)
	t.Cleanup(aggregator.connPool.Stop)
	require.NoError(t, aggregator.registry.Register(t.Context(), ServerRegistration{Name: "backend"}, downstream))
	require.Equal(t, "x_backend_poll", aggregator.registry.ExposedToolName("backend", "poll"))
	musterHTTP := httptest.NewServer(server.NewStreamableHTTPServer(publicPrincipalTestServer(t, aggregator)))
	t.Cleanup(musterHTTP.Close)

	caller, err := client.NewStreamableHttpClient(musterHTTP.URL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = caller.Close() })
	require.NoError(t, caller.Start(t.Context()))
	_, err = caller.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)
	result, err := caller.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: "call_tool", Arguments: map[string]any{"name": "x_backend_poll"},
	}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	require.NotNil(t, result.Meta)
	require.Equal(t, float64(1500), result.Meta.AdditionalFields["nextPollMs"])
	dispatched, ok := metatools.DispatchedToolFromMeta(result.Meta)
	require.True(t, ok)
	require.Equal(t, metatools.DispatchedTool{Name: "x_backend_poll", Server: "backend", ServerTool: "poll"}, dispatched)
	var envelope struct {
		Meta map[string]any `json:"_meta"`
	}
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcp.TextContent).Text), &envelope))
	require.Equal(t, float64(1500), envelope.Meta["nextPollMs"])
	require.Equal(t, "backend-value", envelope.Meta[metatools.MetaKeyDispatchedTool])
}
