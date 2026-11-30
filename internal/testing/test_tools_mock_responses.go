package testing

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

// toolResponseKeys are the keys of a mock tool response, as mcp_servers
// declares them.
var toolResponseKeys = []string{"condition", "response", api.FieldError, "delay", "meta"}

// handleSetMockToolResponses replaces a mock tool's responses, in the shape
// mcp_servers declares them, from its next call on. muster is not told: the
// tool list is the same, as when the world behind a real backend moves on
// (a board item moved, CI turned green). test_add_mock_tool, in contrast,
// changes the tool list and notifies.
//
// Args:
//   - server: Required. Name of the mock MCP server.
//   - tool: Required. The tool to answer differently.
//   - responses: Required. The new responses, at least one.
func (h *TestToolsHandler) handleSetMockToolResponses(_ context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, _, err := stringArg(args, "server")
	if err != nil || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	tool, _, err := stringArg(args, "tool")
	if err != nil || tool == "" {
		return nil, fmt.Errorf("tool argument is required")
	}
	responses, err := toolResponsesArg(args["responses"])
	if err != nil {
		return nil, err
	}
	srv, err := h.lookupRecordingMockServer(serverName)
	if err != nil {
		return nil, err
	}
	if err := srv.SetToolResponses(tool, responses); err != nil {
		return nil, err
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Mock tool '%s' of server '%s' answers from %d new response(s)", tool, serverName, len(responses)),
		api.FieldServer:  serverName,
		"tool":           tool,
		"responses":      len(responses),
	}, nil
}

// toolResponsesArg reads the responses argument strictly: a list of at least
// one object, each with only the keys a mock tool response has.
func toolResponsesArg(raw interface{}) ([]mock.ToolResponse, error) {
	list, ok := raw.([]interface{})
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("responses argument is required: a list of at least one {%s}", strings.Join(toolResponseKeys, ", "))
	}
	responses := make([]mock.ToolResponse, 0, len(list))
	for i, item := range list {
		fields, ok := toStringMap(item)
		if !ok {
			return nil, fmt.Errorf("responses[%d] must be an object, got %T", i, item)
		}
		var unknown []string
		for key := range fields {
			if !slices.Contains(toolResponseKeys, key) {
				unknown = append(unknown, key)
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return nil, fmt.Errorf("responses[%d] has unknown key(s) %s: a response has %s", i, strings.Join(unknown, ", "), strings.Join(toolResponseKeys, ", "))
		}
		if _, present := fields["meta"]; present {
			if _, ok := toStringMap(fields["meta"]); !ok {
				return nil, fmt.Errorf("responses[%d].meta must be an object", i)
			}
		}
		response, _ := toolResponseFrom(item)
		responses = append(responses, response)
	}
	return responses, nil
}

// toolResponseFrom reads one mock tool response as mcp_servers declares it;
// false when raw is not an object.
func toolResponseFrom(raw interface{}) (mock.ToolResponse, bool) {
	fields, ok := toStringMap(raw)
	if !ok {
		return mock.ToolResponse{}, false
	}
	var response mock.ToolResponse
	if condition, ok := toStringMap(fields["condition"]); ok {
		response.Condition = condition
	}
	if value, ok := fields["response"]; ok {
		response.Response = value
	}
	if message, ok := fields[api.FieldError].(string); ok {
		response.Error = message
	}
	if delay, ok := fields["delay"].(string); ok {
		response.Delay = delay
	}
	if meta, ok := toStringMap(fields["meta"]); ok {
		response.Meta = meta
	}
	return response, true
}
