package mcpevents

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// connectEvents serves svc in front of an mcp-go Streamable HTTP server and
// connects an mcp-go client to it, its notifications routed to a Router.
func connectEvents(t *testing.T, svc Service) (Conn, *Router, *client.Client) {
	t.Helper()
	mcpServer := server.NewMCPServer("events-test", "1.0.0",
		server.WithToolCapabilities(false),
		server.WithExtensions(map[string]any{api.MCPEventsExtension: map[string]any{}}))
	mcpServer.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("pong"), nil
	})
	ts := httptest.NewServer(Handler(server.NewStreamableHTTPServer(mcpServer), svc, Options{
		Heartbeat: HeartbeatBounds{Min: 10 * time.Millisecond, Max: time.Minute, Default: time.Second},
	}))
	t.Cleanup(ts.Close)

	tr, err := transport.NewStreamableHTTP(ts.URL)
	require.NoError(t, err)
	c := client.NewClient(tr)
	require.NoError(t, c.Start(t.Context()))
	t.Cleanup(func() { _ = c.Close() })
	initialized, err := c.Initialize(t.Context(), mcp.InitializeRequest{Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "test"}}})
	require.NoError(t, err)
	require.Equal(t, mcp.ProtocolVersion20260728, initialized.ProtocolVersion)
	supported, _ := Supports(initialized.Capabilities)
	require.True(t, supported)

	router := &Router{}
	c.OnNotification(func(n mcp.JSONRPCNotification) { router.Route(n) })
	return Conn{Transport: c.GetTransport(), ProtocolVersion: initialized.ProtocolVersion, ClientInfo: mcp.Implementation{Name: "test"}, StreamableHTTP: true}, router, c
}

func TestEventsRoundTripThroughMCPGo(t *testing.T) {
	region := api.MCPEventType{Name: "incident.created", Delivery: []string{"poll", "push"},
		InputSchema: json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`)}
	streamed := make(chan context.Context, 1)
	svc := describingService{types: map[string]api.MCPEventType{region.Name: region}, fakeService: fakeService{
		list: func(context.Context, string) (*api.MCPEventList, error) {
			return &api.MCPEventList{Events: []api.MCPEventType{region}}, nil
		},
		poll: func(_ context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			cursor := "c1"
			return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{{EventID: "e1", Name: req.Name, Timestamp: "2026-01-01T00:00:00Z", Data: json.RawMessage(`{"region":"eu"}`)}}, Cursor: &cursor}, nil
		},
		stream: func(ctx context.Context, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
			cursor := "c1"
			if err := sink.Active(api.MCPEventStreamActive{Cursor: req.Cursor, HeartbeatMs: *req.HeartbeatMs}); err != nil {
				return err
			}
			if err := sink.Event(api.MCPEventOccurrence{EventID: "e1", Name: req.Name, Data: json.RawMessage(`{}`), Cursor: &cursor}); err != nil {
				return err
			}
			streamed <- ctx
			<-ctx.Done()
			return ctx.Err()
		},
	}}
	conn, router, c := connectEvents(t, svc)

	types, err := ListAll(t.Context(), conn)
	require.NoError(t, err)
	require.Equal(t, []api.MCPEventType{region}, types)

	args := map[string]any{"region": "eu"}
	polled, err := Poll(t.Context(), conn, api.MCPEventPollRequest{Name: region.Name, Arguments: args}, &types[0])
	require.NoError(t, err)
	require.Equal(t, "e1", polled.Events[0].EventID)
	require.Equal(t, "c1", *polled.Cursor)

	_, err = Poll(t.Context(), conn, api.MCPEventPollRequest{Name: region.Name, Arguments: args}, nil)
	require.True(t, IsHeaderMismatch(err), "without the Mcp-Param-Region header the server refuses: %v", err)

	_, err = Send(t.Context(), conn, MethodSubscribe, map[string]any{"name": region.Name})
	e, ok := api.AsMCPEventError(err)
	require.True(t, ok)
	require.Equal(t, api.MCPEventsUnsupported, e.Code)

	// Everything else is still served by mcp-go.
	tools, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)

	// A stream: confirmed, an event, heartbeats from the server while
	// nothing happens; the client's end reaches the service.
	sink := &recordingSink{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	heartbeat := int64(20)
	go func() {
		done <- Stream(ctx, conn, router, api.MCPEventStreamRequest{Name: region.Name, Arguments: args, HeartbeatMs: &heartbeat}, &types[0], sink, StreamOptions{})
	}()
	serverCtx := <-streamed
	require.Eventually(t, func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		return len(sink.heartbeats) >= 2
	}, 10*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	<-serverCtx.Done()

	sink.mu.Lock()
	defer sink.mu.Unlock()
	require.Equal(t, int64(20), sink.active[0].HeartbeatMs)
	require.Equal(t, "e1", sink.events[0].EventID)
	require.Equal(t, "c1", *sink.heartbeats[0], "heartbeats carry the last cursor")
}

func TestStreamGracefulEndAndTerminationThroughMCPGo(t *testing.T) {
	end := make(chan error, 1)
	svc := fakeService{stream: func(_ context.Context, _ api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
		if err := sink.Active(api.MCPEventStreamActive{}); err != nil {
			return err
		}
		return <-end
	}}
	conn, router, _ := connectEvents(t, svc)

	end <- nil
	require.NoError(t, Stream(t.Context(), conn, router, api.MCPEventStreamRequest{Name: "x"}, nil, &recordingSink{}, StreamOptions{}))

	end <- api.NewMCPEventError(api.MCPEventsForbidden, "Forbidden", map[string]any{"reason": "revoked"})
	err := Stream(t.Context(), conn, router, api.MCPEventStreamRequest{Name: "x"}, nil, &recordingSink{}, StreamOptions{})
	e, ok := api.AsMCPEventError(err)
	require.True(t, ok)
	require.Equal(t, api.MCPEventsForbidden, e.Code)
}
