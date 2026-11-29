package testing

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

// mockServerRedeployer is the part of a mock MCP HTTP server (plain or
// OAuth-protected) that the redeploy test tool drives.
type mockServerRedeployer interface {
	Redeploy(change mock.ToolSetChange) error
	Port() int
}

// handleRedeployMockServer replaces a running mock MCP server's process
// behind its port: every MCP session it held is forgotten, the port never
// stops accepting, and the tools stay unless the step names what the new
// process offers differently -- a backend pod replaced behind the same
// Service, by the same image or by one with other tools. muster's client
// meets a 404 for the session it holds on its next call. A changed tool set
// is announced to nobody: the new process has never seen muster's session,
// so no notifications/tools/list_changed goes out -- the silent redeployment
// the aggregator's capability poll is for. Distinct from
// test_stop_mock_server/test_start_mock_server, where the endpoint refuses
// connections for a while.
//
// Args:
//   - server: Required. Name of the mock MCP server to redeploy.
//   - add_tools: Optional. Tools the new process offers that the old one did
//     not, each {name, description, input_schema}; a tool of a name already
//     served is replaced, which is how a redeploy changes a tool's schema.
//   - remove_tools: Optional. Names of tools the new process no longer serves.
func (h *TestToolsHandler) handleRedeployMockServer(_ context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	change, err := toolSetChangeFromArgs(args)
	if err != nil {
		return nil, err
	}
	srv, err := h.lookupMockServer(serverName)
	if err != nil {
		return nil, err
	}
	redeployer, ok := srv.(mockServerRedeployer)
	if !ok {
		return nil, fmt.Errorf("mock server %s cannot be redeployed", serverName)
	}
	if err := redeployer.Redeploy(change); err != nil {
		return nil, fmt.Errorf("failed to redeploy mock server %s: %w", serverName, err)
	}
	message := fmt.Sprintf("Redeployed mock server '%s' on port %d: sessions forgotten, %s", serverName, redeployer.Port(), change.Summary())
	if h.debug {
		h.logger.Debug("%s\n", message)
	}
	result := map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: message,
		api.FieldServer:  serverName,
		"port":           redeployer.Port(),
	}
	if len(change.Add) > 0 {
		added := make([]string, 0, len(change.Add))
		for _, tool := range change.Add {
			added = append(added, tool.Name)
		}
		result["tools_added"] = added
	}
	if len(change.Remove) > 0 {
		result["tools_removed"] = change.Remove
	}
	return result, nil
}

// toolSetChangeFromArgs reads the tool set a redeploy step gives the new
// process: add_tools, a list of {name, description}, each answering
// {status: ok, tool: <name>} like a tool test_add_mock_tool adds; and
// remove_tools, a list of names. Both optional.
func toolSetChangeFromArgs(args map[string]interface{}) (mock.ToolSetChange, error) {
	var change mock.ToolSetChange
	if raw, present := args["add_tools"]; present {
		list, ok := raw.([]interface{})
		if !ok {
			return change, fmt.Errorf("add_tools must be a list of {name, description}")
		}
		for _, item := range list {
			spec, ok := item.(map[string]interface{})
			name, _ := spec["name"].(string)
			if !ok || name == "" {
				return change, fmt.Errorf("every add_tools entry needs a name")
			}
			description, _ := spec["description"].(string)
			inputSchema, _ := spec["input_schema"].(map[string]interface{})
			change.Add = append(change.Add, mock.ToolConfig{
				Name:        name,
				Description: description,
				InputSchema: inputSchema,
				Responses: []mock.ToolResponse{
					{Response: map[string]interface{}{api.FieldStatus: "ok", "tool": name}},
				},
			})
		}
	}
	if raw, present := args["remove_tools"]; present {
		list, ok := raw.([]interface{})
		if !ok {
			return change, fmt.Errorf("remove_tools must be a list of tool names")
		}
		for _, item := range list {
			name, ok := item.(string)
			if !ok || name == "" {
				return change, fmt.Errorf("every remove_tools entry must be a tool name")
			}
			change.Remove = append(change.Remove, name)
		}
	}
	return change, nil
}

// handleSetMockServerAuth flips a running OAuth-capable mock MCP server
// between answering anonymously and requiring a bearer token (401 with the
// RFC 9728 challenge and metadata) -- the rollover of a backend from an
// anonymous pod to one that is an OAuth resource server, or back. The mock
// needs oauth.mock_oauth_server_ref; oauth.required is its initial state.
//
// Args:
//   - server: Required. Name of the mock MCP server.
//   - required: Required. true demands a token, false answers anonymously.
func (h *TestToolsHandler) handleSetMockServerAuth(_ context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	required, ok := args["required"].(bool)
	if !ok {
		return nil, fmt.Errorf("required argument is required and must be a boolean")
	}
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	srv := h.instanceManager.GetProtectedMCPServer(h.currentInstance.ID, serverName)
	if srv == nil {
		if h.instanceManager.GetMockHTTPServer(h.currentInstance.ID, serverName) != nil {
			return nil, fmt.Errorf("mock server %s has no authorization server to require tokens from: give it oauth.mock_oauth_server_ref (oauth.required sets its initial state)", serverName)
		}
		return nil, fmt.Errorf("mock server %s not found for instance %s", serverName, h.currentInstance.ID)
	}
	srv.SetAuthRequired(required)
	state := "answers anonymously"
	if required {
		state = "requires a bearer token (401 with resource metadata)"
	}
	if h.debug {
		h.logger.Debug("Mock server '%s' now %s\n", serverName, state)
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Mock server '%s' now %s", serverName, state),
		api.FieldServer:  serverName,
		"required":       required,
	}, nil
}

// handleGetMockServerRejections reports the 401s an OAuth-capable mock MCP
// server answered: all of them, and those whose bearer had expired.
//
// Args:
//   - server: Required. The mock server's name.
func (h *TestToolsHandler) handleGetMockServerRejections(_ context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	srv := h.instanceManager.GetProtectedMCPServer(h.currentInstance.ID, serverName)
	if srv == nil {
		return nil, fmt.Errorf("mock server %s has no token validator: give it oauth.mock_oauth_server_ref or oauth.trust_issuer_ref", serverName)
	}
	rejected, expired := srv.Rejections()
	return map[string]interface{}{
		api.FieldSuccess:   true,
		api.FieldServer:    serverName,
		"rejected":         rejected,
		"rejected_expired": expired,
	}, nil
}
