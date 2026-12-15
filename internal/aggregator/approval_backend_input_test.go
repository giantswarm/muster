package aggregator

import (
	"context"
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

// One write that asks for approval and then, from its server, for a key is
// approved once: the retry carrying the key runs on the approval the call
// used. Another call of the same write asks again.
func TestGate_ApprovalHoldsForTheBackendInputRetry(t *testing.T) {
	rig := newGateRig(t)
	client := &keyAskingClient{mockMCPClient: mockMCPClient{tools: []mcp.Tool{{Name: "create_connector"}}}}
	require.NoError(t, rig.server.RegisterServer(context.Background(), ServerRegistration{Name: "connectors"}, client))
	_ = rig.server.registry.GetAllTools()
	registerApprovals(t, map[string]*api.MCPServerApproval{"connectors": {Rule: toolapproval.ApprovalAsk}})

	args := map[string]any{"name": "echo"}
	callWith := func(args map[string]any) mcpserver.ToolHandlerFunc {
		return rig.server.urlElicitation()(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return rig.server.CallToolInternal(ctx, "x_connectors_create_connector", args)
		})
	}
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
	id := strings.TrimPrefix(approvalRequest.Elicitation.URL, "https://muster.example.com/approvals/")
	require.NoError(t, rig.store.Decide(context.Background(), id, true, alice))

	keyAsked, err := callWith(args)(ctx, request(asked.RequestState, acceptedApproval()))
	require.NoError(t, err)
	require.Equal(t, mcp.ResultTypeInputRequired, keyAsked.ResultType)
	require.Contains(t, keyAsked.InputRequests, testBackendInputKey, "the server asks for the key")
	require.Equal(t, 1, client.dispatched())

	done, err := callWith(args)(ctx, request(keyAsked.RequestState, accepted()))
	require.NoError(t, err)
	require.False(t, done.IsError, "the retry with the key runs on the approval the call used")
	require.Equal(t, "created", done.Content[0].(mcp.TextContent).Text)
	require.Equal(t, 2, client.dispatched())

	again, err := callWith(args)(ctx, request("", nil))
	require.NoError(t, err)
	require.Contains(t, again.InputRequests, approvalInputKey, "another call asks again")
	require.Equal(t, 2, client.dispatched())

	_, err = callWith(map[string]any{"name": "other"})(ctx, func() mcp.CallToolRequest {
		req := request(keyAsked.RequestState, accepted())
		req.Params.Arguments = map[string]any{"name": "other"}
		return req
	}())
	requireInvalidParams(t, err)
	require.Equal(t, 2, client.dispatched(), "other arguments never run on the held approval")
}

func TestSealedRequestState_HeldApprovalIsComplete(t *testing.T) {
	backend := func(approval *heldApproval) sealedRequestState {
		return sealedRequestState{Kind: stateKindBackend, Backend: &backendInputState{Server: "connectors", Tool: "create_connector", Approval: approval}}
	}
	require.True(t, backend(&heldApproval{ID: "a", ArgumentsHash: "h"}).valid())
	require.False(t, backend(&heldApproval{ID: "a"}).valid())
	require.False(t, backend(&heldApproval{ArgumentsHash: "h"}).valid())
}
