package mcpserver

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

type eventTransport struct {
	transport.Interface
	requests []transport.JSONRPCRequest
}

func (t *eventTransport) SendRequest(_ context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	t.requests = append(t.requests, r)
	return &transport.JSONRPCResponse{ID: r.ID, Result: []byte(`{"resultType":"complete","events":[],"cursor":"next","truncated":false}`)}, nil
}

type eventClient struct {
	client.MCPClient
	t *eventTransport
}

func (c *eventClient) GetTransport() transport.Interface { return c.t }

func TestNativeEventPollRequiresExtensionAndSendsCursor(t *testing.T) {
	tr := &eventTransport{}
	b := baseMCPClient{connected: true, client: &eventClient{t: tr}, negotiatedProtocolVersion: "2026-07-28"}
	_, err := b.PollEvents(t.Context(), "received", nil, "")
	require.ErrorContains(t, err, "does not advertise")
	require.Empty(t, tr.requests)
	b.serverCapabilities.Extensions = map[string]any{"io.modelcontextprotocol/events": map[string]any{}}
	args := map[string]any{"mailbox": "billing"}
	for _, cursor := range []string{"", "next"} {
		r, err := b.PollEvents(t.Context(), "received", args, cursor)
		require.NoError(t, err)
		require.Equal(t, "next", r["cursor"])
	}
	require.Len(t, tr.requests, 2)
	for _, r := range tr.requests {
		require.Equal(t, "events/poll", r.Method)
		require.Equal(t, r.Method, r.Header.Get(mcp.HeaderMethod))
		require.Equal(t, args, r.Params.(map[string]any)["arguments"])
	}
	require.Nil(t, tr.requests[0].Params.(map[string]any)["cursor"])
	require.Equal(t, "next", tr.requests[1].Params.(map[string]any)["cursor"])
	require.NotEqual(t, tr.requests[0].ID, tr.requests[1].ID)
}
