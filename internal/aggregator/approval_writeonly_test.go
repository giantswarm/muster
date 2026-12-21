package aggregator

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
)

// deploySchema takes a release name, a password and secret values, both
// writeOnly, and options with one writeOnly field.
func deploySchema() mcp.ToolInputSchema {
	return mcp.ToolInputSchema{Type: "object", Properties: map[string]any{
		"name":         map[string]any{"type": "string", "title": "Release"},
		"password":     map[string]any{"type": "string", "writeOnly": true},
		"secretValues": map[string]any{"type": "object", "writeOnly": true},
		"options": map[string]any{"type": "object", "properties": map[string]any{
			"token":   map[string]any{"type": "string", "writeOnly": true},
			"verbose": map[string]any{"type": "boolean"},
		}},
	}}
}

// newWriteOnlyRig registers a connector whose deploy tool asks and takes
// writeOnly arguments.
func newWriteOnlyRig(t *testing.T) *gateRig {
	t.Helper()
	ctx := context.Background()
	server, err := NewAggregatorServer(ctx, AggregatorConfig{Host: "localhost", Port: 0}, nil)
	require.NoError(t, err)
	client := &countingMCPClient{mockMCPClient: mockMCPClient{tools: []mcp.Tool{{Name: "deploy", InputSchema: deploySchema()}}}}
	require.NoError(t, server.RegisterServer(ctx, ServerRegistration{Name: "apps"}, client))
	_ = server.registry.GetAllTools()
	registerApprovals(t, map[string]*api.MCPServerApproval{"apps": {Rule: toolapproval.ApprovalAsk}})
	store := approval.NewMemoryStore()
	api.RegisterApprovalStore(store)
	api.RegisterBrowserIdentity(&stubBrowserIdentity{})
	t.Cleanup(func() {
		api.RegisterApprovalStore(nil)
		api.RegisterBrowserIdentity(nil)
	})
	server.approval.page = &approval.Page{PublicURL: "https://muster.example.com"}
	return &gateRig{server: server, client: client, store: store, ctx: personContext(alice, "session-1")}
}

// A writeOnly argument is never shown, on the page or in its details; the
// approval still binds and dispatches the exact values, so another secret
// asks anew.
func TestGate_WriteOnlyArgumentsAreHidden(t *testing.T) {
	rig := newWriteOnlyRig(t)
	args := map[string]any{
		"name":         "web",
		"password":     "hunter2",
		"secretValues": map[string]any{"db": "s3cret"},
		"options":      map[string]any{"token": "tok-123", "verbose": true},
	}
	result, err := rig.server.CallToolInternal(rig.ctx, "x_apps_deploy", args)
	require.NoError(t, err)
	id := approvalIDOf(t, result)

	request, err := rig.store.Get(context.Background(), id)
	require.NoError(t, err)
	canonical, hash, err := approval.Canonical(args)
	require.NoError(t, err)
	assert.Equal(t, canonical, request.Arguments, "the exact canonical arguments are stored")
	assert.Equal(t, hash, request.ArgumentsHash)

	shown := map[string]api.ApprovalArgument{}
	for _, argument := range request.Display.Arguments {
		shown[argument.Key] = argument
	}
	assert.Equal(t, api.ApprovalArgument{Key: "name", Label: "Release", Value: `"web"`, Type: "string"}, shown["name"], "a value not writeOnly is shown")
	assert.Equal(t, api.ApprovalArgument{Key: "password", Label: "Password", Value: "hidden (writeOnly), 9 bytes", Type: "string"}, shown["password"])
	assert.Equal(t, api.ApprovalArgument{Key: "secretValues", Label: "Secret values", Value: "hidden (writeOnly), 15 bytes", Type: "object"}, shown["secretValues"])
	assert.Equal(t, `{"token":"hidden (writeOnly), 9 bytes","verbose":true}`, shown["options"].Value, "a nested writeOnly field is hidden")
	assert.Equal(t, `{"name":"web","options":{"token":"hidden (writeOnly), 9 bytes","verbose":true},"password":"hidden (writeOnly), 9 bytes","secretValues":"hidden (writeOnly), 15 bytes"}`,
		request.Display.Details)
	for _, secret := range []string{"hunter2", "s3cret", "tok-123"} {
		assert.NotContains(t, approval.ShownDetails(request), secret)
		for _, argument := range request.Display.Arguments {
			assert.NotContains(t, argument.Value, secret)
		}
	}

	other := map[string]any{"name": "web", "password": "hunter3", "secretValues": map[string]any{"db": "s3cret"}, "options": map[string]any{"token": "tok-123", "verbose": true}}
	again, err := rig.server.CallToolInternal(rig.ctx, "x_apps_deploy", other)
	require.NoError(t, err)
	otherID := approvalIDOf(t, again)
	assert.NotEqual(t, id, otherID, "another secret is another call")
	otherRequest, err := rig.store.Get(context.Background(), otherID)
	require.NoError(t, err)
	assert.Equal(t, request.Display.Details, otherRequest.Display.Details, "both look alike on the page")
	assert.NotEqual(t, request.ArgumentsHash, otherRequest.ArgumentsHash, "and bind different values")

	require.NoError(t, rig.store.Decide(context.Background(), id, true, alice))
	result, err = rig.server.CallToolInternal(rig.ctx, "x_apps_deploy", other)
	require.NoError(t, err)
	assert.Equal(t, otherID, approvalIDOf(t, result), "approving one secret does not run the other")
	assert.Zero(t, rig.client.count("deploy"))

	result, err = rig.server.CallToolInternal(rig.ctx, "x_apps_deploy", args)
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Equal(t, 1, rig.client.count("deploy"))
	assert.Equal(t, args, rig.client.args, "the exact approved values are dispatched")
}

// A call without writeOnly values has no separate details: the page shows
// the canonical arguments.
func TestShownArguments_NothingHidden(t *testing.T) {
	arguments, details := shownArguments(deploySchema(), map[string]any{"name": "web", "options": map[string]any{"verbose": false}})
	assert.Empty(t, details)
	assert.Equal(t, `{"verbose":false}`, arguments[1].Value)
}

// Array items and values the schema does not describe are followed as far
// as the schema goes; the arguments are never modified.
func TestMaskWriteOnly(t *testing.T) {
	schema := map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
		"key": map[string]any{"writeOnly": true},
	}}}
	value := []any{map[string]any{"key": "k1", "id": 1.0}, map[string]any{"id": 2.0}}
	masked, hidden := maskWriteOnly(schema, value)
	assert.True(t, hidden)
	assert.Equal(t, []any{map[string]any{"key": `hidden (writeOnly), 4 bytes`, "id": 1.0}, map[string]any{"id": 2.0}}, masked)
	assert.Equal(t, "k1", value[0].(map[string]any)["key"], "the arguments are not modified")

	_, hidden = maskWriteOnly(nil, "plain")
	assert.False(t, hidden)
	assert.Equal(t, "hidden (writeOnly), 4 bytes", shownValue(map[string]any{"writeOnly": true}, 1234.0))
}

// A workflow step's argument the step tool's schema marks writeOnly is
// hidden among the steps the page lists.
func TestWorkflowGate_WriteOnlyStepArgumentsAreHidden(t *testing.T) {
	rig := newWriteOnlyRig(t)
	workflows := &fakeWorkflows{server: rig.server, defs: map[string]*api.Workflow{
		"ship": {Name: "ship", Steps: []api.WorkflowStep{
			{ID: "deploy", Tool: "x_apps_deploy", Args: map[string]any{"name": "web", "password": "hunter2"}},
		}},
	}}
	previous := api.GetWorkflow()
	api.RegisterWorkflow(workflows)
	t.Cleanup(func() { api.RegisterWorkflow(previous) })

	result, err := rig.server.CallToolInternal(rig.ctx, "workflow_ship", map[string]any{})
	require.NoError(t, err)
	request, err := rig.store.Get(context.Background(), approvalIDOf(t, result))
	require.NoError(t, err)
	require.Len(t, request.Display.Steps, 1)
	assert.Equal(t, []api.ApprovalArgument{
		{Key: "name", Label: "Release", Value: `"web"`, Type: "string"},
		{Key: "password", Label: "Password", Value: "hidden (writeOnly), 9 bytes", Type: "string"},
	}, request.Display.Steps[0].Arguments)
}

// A tool whose schema is carried raw is read the same way.
func TestInputSchema_Raw(t *testing.T) {
	tool := mcp.Tool{Name: "deploy", RawInputSchema: []byte(`{"type":"object","properties":{"password":{"type":"string","writeOnly":true}}}`)}
	arguments, details := shownArguments(inputSchema(tool), map[string]any{"password": "hunter2"})
	assert.Equal(t, "hidden (writeOnly), 9 bytes", arguments[0].Value)
	assert.Equal(t, `{"password":"hidden (writeOnly), 9 bytes"}`, details)
	assert.Empty(t, inputSchema(mcp.Tool{RawInputSchema: []byte("not json")}).Properties)
}
