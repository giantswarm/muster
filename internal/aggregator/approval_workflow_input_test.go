package aggregator

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
)

// A workflow's approval is not restored when one of its steps' servers asks
// for input: the workflow's own result never carries the step's input
// request, so the retry of the workflow asks again and no step runs twice
// on one approval.
func TestWorkflowGate_StepInputRequestDoesNotRestoreTheApproval(t *testing.T) {
	t.Run("failed run as an error result", func(t *testing.T) { testStepInputRequest(t, true) })
	t.Run("failed run as an error", func(t *testing.T) { testStepInputRequest(t, false) })
}

func testStepInputRequest(t *testing.T, failAsResult bool) {
	rig := newWorkflowRig(t)
	rig.workflows.failAsResult = failAsResult
	client := &keyAskingClient{mockMCPClient: mockMCPClient{tools: []mcp.Tool{{Name: "create_connector"}}}}
	require.NoError(t, rig.server.RegisterServer(t.Context(), ServerRegistration{Name: "connectors"}, client))
	_ = rig.server.registry.GetAllTools()
	manager := api.GetMCPServerManager().(*stubMCPServerManager)
	manager.servers["connectors"] = api.MCPServerInfo{Name: "connectors", Type: "streamable-http", Approval: &api.MCPServerApproval{Rule: toolapproval.ApprovalAsk}}
	rig.workflows.defs["connect"] = &api.Workflow{Name: "connect", Steps: []api.WorkflowStep{
		{ID: "find", Tool: "x_github_get_issue", Args: map[string]any{"id": 1.0}},
		{ID: "create", Tool: "x_connectors_create_connector", Args: map[string]any{"name": "echo"}},
	}}

	capabilities := urlElicitationCapabilities()
	ctx := mcpserver.WithRequestProtocolInfo(withTestCaller(rig.ctx), &mcpserver.RequestProtocolInfo{
		Modern: true, ProtocolVersion: mcp.ProtocolVersion20260728, ClientCapabilities: &capabilities,
	})
	run := mcpserver.ToolHandlerFunc(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return rig.server.CallToolInternal(ctx, "workflow_connect", map[string]any{})
	})
	call := func(state string, responses mcp.InputResponses) (*mcp.CallToolResult, error) {
		var req mcp.CallToolRequest
		req.Params.Name = "workflow_connect"
		req.Params.Arguments = map[string]any{}
		req.Params.RequestState, req.Params.InputResponses = state, responses
		return rig.server.urlElicitation()(run)(ctx, req)
	}

	asked, err := call("", nil)
	require.NoError(t, err)
	first := asked.InputRequests[approvalInputKey].Elicitation
	require.NotNil(t, first, "the workflow asks up front")
	require.NoError(t, rig.store.Decide(t.Context(), approvalID(first.URL), true, alice))

	failed, err := call(asked.RequestState, acceptedApproval())
	if failAsResult {
		require.NoError(t, err)
		require.True(t, failed.IsError, "the step's input request fails the run")
		require.NotEqual(t, mcp.ResultTypeInputRequired, failed.ResultType, "the workflow passes on no input request")
	} else {
		require.Error(t, err, "the step's input request fails the run")
	}
	assert.Equal(t, []string{"find"}, rig.workflows.ran)
	assert.Equal(t, 1, client.dispatched())

	again, err := call("", nil)
	require.NoError(t, err)
	second := again.InputRequests[approvalInputKey].Elicitation
	require.NotNil(t, second, "the retry of the workflow asks again")
	assert.NotEqual(t, approvalID(first.URL), approvalID(second.URL))
	assert.Equal(t, []string{"find"}, rig.workflows.ran, "no step reruns on the used approval")
	assert.Equal(t, 1, client.dispatched())
}
