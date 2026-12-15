package aggregator

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
)

// keyAskingClient answers its first dispatch with a URL elicitation for a
// key, as a 2026-07-28 manager whose key is not saved yet, and every later
// one with a result.
type keyAskingClient struct {
	mockMCPClient
	mu    sync.Mutex
	calls int
}

func (c *keyAskingClient) CallTool(context.Context, string, map[string]any) (*mcp.CallToolResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls == 1 {
		return mcpserver.NewInputRequestBuilder(testBackendState).Elicit(testBackendInputKey, mcp.ElicitationParams{
			Mode: mcp.ElicitationModeURL, Message: "A key is missing.", URL: testCredentialFormURL,
		}).ToolResult(), nil
	}
	return mcp.NewToolResultText("created"), nil
}

func (c *keyAskingClient) dispatched() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func acceptedApproval() mcp.InputResponses {
	return mcp.InputResponses{approvalInputKey: mcp.NewElicitationInputResponse(mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept},
	})}
}

// keyAskingRig registers a connectors server whose writes ask for approval
// and whose first run asks for a key.
func keyAskingRig(t *testing.T) (*gateRig, *keyAskingClient, func(args map[string]any) mcpserver.ToolHandlerFunc) {
	t.Helper()
	rig := newGateRig(t)
	client := &keyAskingClient{mockMCPClient: mockMCPClient{tools: []mcp.Tool{{Name: "create_connector"}}}}
	require.NoError(t, rig.server.RegisterServer(t.Context(), ServerRegistration{Name: "connectors"}, client))
	_ = rig.server.registry.GetAllTools()
	registerApprovals(t, map[string]*api.MCPServerApproval{"connectors": {Rule: toolapproval.ApprovalAsk}})
	callWith := func(args map[string]any) mcpserver.ToolHandlerFunc {
		return rig.server.urlElicitation()(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return rig.server.CallToolInternal(ctx, "x_connectors_create_connector", args)
		})
	}
	return rig, client, callWith
}

func approvalID(link string) string {
	return link[strings.LastIndex(link, "/")+1:]
}

// One write that asks for approval and then, from its server, for a key is
// approved once: the run the server answered with input_required gives the
// approval back, and the retry carrying the key consumes it. Replaying that
// retry's requestState, or calling again, asks again.
func TestGate_ApprovalIsUsedUpOnlyByARunThatCompletes(t *testing.T) {
	rig, client, callWith := keyAskingRig(t)
	args := map[string]any{"name": "echo"}
	capabilities := urlElicitationCapabilities()
	ctx := mcpserver.WithRequestProtocolInfo(withTestCaller(rig.ctx), &mcpserver.RequestProtocolInfo{
		Modern: true, ProtocolVersion: mcp.ProtocolVersion20260728, ClientCapabilities: &capabilities,
	})
	request := func(state string, responses mcp.InputResponses) mcp.CallToolRequest {
		var req mcp.CallToolRequest
		req.Params.Name = "x_connectors_create_connector"
		req.Params.Arguments = args
		req.Params.RequestState, req.Params.InputResponses = state, responses
		return req
	}

	asked, err := callWith(args)(ctx, request("", nil))
	require.NoError(t, err)
	approvalRequest := asked.InputRequests[approvalInputKey]
	require.NotNil(t, approvalRequest.Elicitation, "the call asks for approval")
	require.NoError(t, rig.store.Decide(t.Context(), approvalID(approvalRequest.Elicitation.URL), true, alice))

	keyAsked, err := callWith(args)(ctx, request(asked.RequestState, acceptedApproval()))
	require.NoError(t, err)
	require.Equal(t, mcp.ResultTypeInputRequired, keyAsked.ResultType)
	require.Contains(t, keyAsked.InputRequests, testBackendInputKey, "the server asks for the key")
	require.NotContains(t, keyAsked.InputRequests, approvalInputKey)
	require.Equal(t, 1, client.dispatched())

	done, err := callWith(args)(ctx, request(keyAsked.RequestState, accepted()))
	require.NoError(t, err)
	require.False(t, done.IsError, "the retry with the key runs on the restored approval")
	require.Equal(t, "created", done.Content[0].(mcp.TextContent).Text)
	require.Equal(t, 2, client.dispatched())

	replayed, err := callWith(args)(ctx, request(keyAsked.RequestState, accepted()))
	require.NoError(t, err)
	require.Contains(t, replayed.InputRequests, approvalInputKey, "a replayed requestState carries no approval")
	require.Equal(t, 2, client.dispatched())

	again, err := callWith(args)(ctx, request("", nil))
	require.NoError(t, err)
	require.Contains(t, again.InputRequests, approvalInputKey, "another call asks again")
	require.Equal(t, 2, client.dispatched())
}

// A 2025-11-25 client is asked for the key with -32042 and retries without a
// requestState: the retry runs on the restored approval all the same.
func TestGate_ApprovalIsRestoredForALegacyRetry(t *testing.T) {
	rig, client, callWith := keyAskingRig(t)
	args := map[string]any{"name": "echo"}
	session := newLegacySession("transport-1", urlElicitationCapabilities())
	ctx := mcpserver.NewMCPServer("muster", "test").WithContext(rig.ctx, session)

	_, err := callWith(args)(ctx, mcp.CallToolRequest{})
	var required mcp.URLElicitationRequiredError
	require.True(t, errors.As(err, &required), "the call asks for approval")
	require.NoError(t, rig.store.Decide(t.Context(), approvalID(required.Elicitations[0].URL), true, alice))

	_, err = callWith(args)(ctx, mcp.CallToolRequest{})
	required = mcp.URLElicitationRequiredError{}
	require.True(t, errors.As(err, &required), "the server asks for the key")
	require.Equal(t, testCredentialFormURL, required.Elicitations[0].URL)
	require.Equal(t, 1, client.dispatched())

	done, err := callWith(args)(ctx, mcp.CallToolRequest{})
	require.NoError(t, err)
	require.Equal(t, "created", done.Content[0].(mcp.TextContent).Text)
	require.Equal(t, 2, client.dispatched())

	_, err = callWith(args)(ctx, mcp.CallToolRequest{})
	required = mcp.URLElicitationRequiredError{}
	require.True(t, errors.As(err, &required))
	require.Contains(t, required.Elicitations[0].URL, "https://muster.example.com/approvals/", "used up by the run that completed")
	require.Equal(t, 2, client.dispatched())
}
