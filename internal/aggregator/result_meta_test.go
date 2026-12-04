package aggregator

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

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
		result.Meta = mcp.NewMetaFromMap(map[string]any{
			"com.example/pollAfterMs":       1500,
			metatools.MetaKeyDispatchedTool: "backend-value",
			"muster.giantswarm.io/tool":     "opaque-backend-value",
			mcp.MetaKeyServerInfo:           map[string]any{"name": "backend", "version": "test"},
		})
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

	for _, version := range []string{mcp.LATEST_LEGACY_PROTOCOL_VERSION, mcp.ProtocolVersion20260728} {
		t.Run(version, func(t *testing.T) {
			caller := connectToMuster(t, musterHTTP.URL, version, mcp.ClientCapabilities{}, nil)
			result, err := caller.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{
				Name: "call_tool", Arguments: map[string]any{"name": "x_backend_poll"},
			}})
			require.NoError(t, err)
			require.False(t, result.IsError, "%v", result.Content)
			require.NotNil(t, result.Meta)
			require.Equal(t, float64(1500), result.Meta.AdditionalFields["com.example/pollAfterMs"])
			require.Equal(t, "opaque-backend-value", result.Meta.AdditionalFields["muster.giantswarm.io/tool"])
			dispatched, ok := metatools.DispatchedToolFromMeta(result.Meta)
			require.True(t, ok)
			require.Equal(t, metatools.DispatchedTool{Name: "x_backend_poll", Server: "backend", ServerTool: "poll"}, dispatched)
			if mcp.IsModernProtocol(version) {
				require.NotNil(t, result.Meta.ServerInfo())
				require.Equal(t, "muster", result.Meta.ServerInfo().Name)
			} else {
				require.Nil(t, result.Meta.ServerInfo())
			}
			var envelope struct {
				Meta map[string]any `json:"_meta"`
			}
			require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcp.TextContent).Text), &envelope))
			require.Equal(t, float64(1500), envelope.Meta["com.example/pollAfterMs"])
			require.Equal(t, "backend-value", envelope.Meta[metatools.MetaKeyDispatchedTool])
			require.Equal(t, "backend", envelope.Meta[mcp.MetaKeyServerInfo].(map[string]any)["name"])
		})
	}
}
