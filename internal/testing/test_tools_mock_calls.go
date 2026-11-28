package testing

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/testing/mock"

	"github.com/mark3labs/mcp-go/mcp"
)

// Test tools over what the in-process HTTP mock MCP servers -- the fakes of
// the edges muster calls -- recorded, and the faults and answers a scenario
// scripts them with between steps.
const (
	// TestToolGetMockCalls reads the JSON-RPC messages a mock MCP HTTP
	// server received: by method (tools/call by default), tool and
	// idempotency key, with how often each key reached it.
	TestToolGetMockCalls = "test_get_mock_calls"
	// TestToolSetMockToolFault makes a mock MCP HTTP server answer the next
	// calls of a tool, or of every tool, with a fault: transient, refusal,
	// bug or hang.
	TestToolSetMockToolFault = "test_set_mock_tool_fault"
	// TestToolClearMockToolFaults removes a mock's tool faults and lets the
	// calls a hang holds through.
	TestToolClearMockToolFaults = "test_clear_mock_tool_faults"
	// TestToolSetMockToolResponses replaces a mock tool's responses between
	// steps without notifying muster: the world behind the edge moved on.
	TestToolSetMockToolResponses = "test_set_mock_tool_responses"
)

// allMethods is the method filter of test_get_mock_calls that keeps every
// message.
const allMethods = "*"

// recordingMockServer is the part of a mock MCP HTTP server (plain or
// OAuth-protected) that records the calls it receives and takes tool faults
// and responses.
type recordingMockServer interface {
	Calls() []mock.RecordedCall
	SetToolFault(tool string, fault mock.Fault, times int, message string) error
	ClearToolFaults(tool string) (cleared, released int)
	SetToolResponses(tool string, responses []mock.ToolResponse) error
}

// lookupRecordingMockServer finds the recording mock of the current
// instance by its MCPServer name. A stdio mock is a subprocess of muster
// serve: nothing in the harness sees its traffic, so it records nothing.
func (h *TestToolsHandler) lookupRecordingMockServer(serverName string) (recordingMockServer, error) {
	srv, err := h.lookupMockServer(serverName)
	if err != nil {
		if h.currentInstance != nil && slices.Contains(h.currentInstance.ExpectedMCPServers, serverName) {
			return nil, fmt.Errorf("mock server %s is not an in-process HTTP mock: a stdio mock runs as a subprocess of muster serve and records nothing; give it config.type streamable-http or sse", serverName)
		}
		return nil, err
	}
	recorder, ok := srv.(recordingMockServer)
	if !ok {
		return nil, fmt.Errorf("mock server %s records no calls", serverName)
	}
	return recorder, nil
}

// stringArg reads an optional string argument; present reports whether it
// was given.
func stringArg(args map[string]interface{}, name string) (value string, present bool, err error) {
	raw, present := args[name]
	if !present || raw == nil {
		return "", false, nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", true, fmt.Errorf("%s must be a string, got %T", name, raw)
	}
	return value, true, nil
}

// mockCallFilter selects recorded calls: by method ("*" for every one),
// and when set by tool and idempotency key.
type mockCallFilter struct {
	method, tool, key string
}

func (f mockCallFilter) matches(call mock.RecordedCall) bool {
	return (f.method == allMethods || call.Method == f.method) &&
		(f.tool == "" || call.Tool == f.tool) &&
		(f.key == "" || call.Key == f.key)
}

// handleGetMockCalls answers what a mock MCP HTTP server recorded: the calls
// that match, in the order it received them, their count, how many of them
// carried each idempotency key, and the most any key was carried
// (max_per_key: 1 is "each key reached the tool once"; 0 when no call
// carried one).
//
// Args:
//   - server: Required. Name of the mock MCP server.
//   - method: Optional. JSON-RPC method, tools/call by default, "*" for all.
//   - tool: Optional. Tool name of a tools/call.
//   - key: Optional. Idempotency key.
func (h *TestToolsHandler) handleGetMockCalls(_ context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, _, err := stringArg(args, "server")
	if err != nil || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	filter := mockCallFilter{method: string(mcp.MethodToolsCall)}
	for name, target := range map[string]*string{"method": &filter.method, "tool": &filter.tool, "key": &filter.key} {
		value, present, err := stringArg(args, name)
		if err != nil {
			return nil, err
		}
		if present {
			if value == "" {
				return nil, fmt.Errorf("%s must not be empty when given", name)
			}
			*target = value
		}
	}
	srv, err := h.lookupRecordingMockServer(serverName)
	if err != nil {
		return nil, err
	}
	report := mockCallsReport(srv.Calls(), filter)
	report[api.FieldSuccess] = true
	report[api.FieldServer] = serverName
	report["method"] = filter.method
	return report, nil
}

// mockCallsReport is the answer of test_get_mock_calls over calls: the
// matching calls, count, keys and max_per_key. Values are plain maps, lists
// and ints, which json_path walks.
func mockCallsReport(calls []mock.RecordedCall, filter mockCallFilter) map[string]interface{} {
	matched := []interface{}{}
	perKey := map[string]int{}
	maxPerKey := 0
	for _, call := range calls {
		if !filter.matches(call) {
			continue
		}
		matched = append(matched, recordedCallView(call))
		if call.Key != "" {
			perKey[call.Key]++
			maxPerKey = max(maxPerKey, perKey[call.Key])
		}
	}
	keys := make(map[string]interface{}, len(perKey))
	for key, n := range perKey {
		keys[key] = n
	}
	return map[string]interface{}{
		"calls":       matched,
		"count":       len(matched),
		"keys":        keys,
		"max_per_key": maxPerKey,
	}
}

// recordedCallView is one recorded call as test_get_mock_calls answers it;
// tool and arguments only for a tools/call.
func recordedCallView(call mock.RecordedCall) map[string]interface{} {
	meta := call.Meta
	if meta == nil {
		meta = map[string]interface{}{}
	}
	view := map[string]interface{}{
		"seq":       call.Seq,
		"method":    call.Method,
		"key":       call.Key,
		"meta":      meta,
		"principal": call.Principal,
		"replica":   call.Replica,
		"at":        call.At.UTC().Format(time.RFC3339Nano),
		"answered":  call.Answered,
	}
	if call.Method == string(mcp.MethodToolsCall) {
		arguments := call.Arguments
		if arguments == nil {
			arguments = map[string]interface{}{}
		}
		view["tool"] = call.Tool
		view["arguments"] = arguments
	}
	return view
}

// handleSetMockToolFault arms a fault on a mock MCP HTTP server: the next
// times calls of the tool -- of every tool when tool is omitted, every call
// until test_clear_mock_tool_faults when times is -- are answered by it.
// The faulted calls are recorded, their answered naming the fault. A
// tool's own fault comes before the server-wide one; arming a tool's fault
// again replaces it.
//
// Args:
//   - server: Required. Name of the mock MCP server.
//   - tool: Optional. The tool whose calls the fault answers.
//   - fault: Required. transient, refusal, bug or hang.
//   - times: Optional. How many calls (at least 1).
//   - message: Optional. The fault's text (503 body, refusal text, error
//     message).
func (h *TestToolsHandler) handleSetMockToolFault(_ context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, _, err := stringArg(args, "server")
	if err != nil || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	faultName, _, err := stringArg(args, "fault")
	if err != nil || faultName == "" {
		return nil, fmt.Errorf("fault argument is required: one of %v", mock.Faults)
	}
	fault, err := mock.ParseFault(faultName)
	if err != nil {
		return nil, err
	}
	tool, _, err := stringArg(args, "tool")
	if err != nil {
		return nil, err
	}
	message, _, err := stringArg(args, "message")
	if err != nil {
		return nil, err
	}
	times := 0
	if _, present := args["times"]; present {
		n, ok := intArg(args, "times")
		if !ok || n < 1 {
			return nil, fmt.Errorf("times must be a positive integer; omit it to fault every call until cleared")
		}
		times = n
	}
	srv, err := h.lookupRecordingMockServer(serverName)
	if err != nil {
		return nil, err
	}
	if err := srv.SetToolFault(tool, fault, times, message); err != nil {
		return nil, err
	}

	which := "every tool"
	if tool != "" {
		which = fmt.Sprintf("tool '%s'", tool)
	}
	calls := "every call until cleared"
	if times > 0 {
		calls = fmt.Sprintf("the next %d call(s)", times)
	}
	result := map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Mock server '%s' answers %s of %s with fault %s", serverName, calls, which, fault),
		api.FieldServer:  serverName,
		"tool":           tool,
		"fault":          string(fault),
		"until_cleared":  times == 0,
	}
	if times > 0 {
		result["times"] = times
	}
	if h.debug {
		h.logger.Debug("%s\n", result[api.FieldMessage])
	}
	return result, nil
}

// handleClearMockToolFaults removes the fault of a tool, or every fault of
// the server when tool is omitted, and lets the calls a hang holds through
// to the tool's response.
//
// Args:
//   - server: Required. Name of the mock MCP server.
//   - tool: Optional. The tool whose fault to remove.
func (h *TestToolsHandler) handleClearMockToolFaults(_ context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, _, err := stringArg(args, "server")
	if err != nil || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	tool, _, err := stringArg(args, "tool")
	if err != nil {
		return nil, err
	}
	srv, err := h.lookupRecordingMockServer(serverName)
	if err != nil {
		return nil, err
	}
	cleared, released := srv.ClearToolFaults(tool)
	which := "every tool"
	if tool != "" {
		which = fmt.Sprintf("tool '%s'", tool)
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Cleared %d fault(s) of %s on mock server '%s'; released %d held call(s)", cleared, which, serverName, released),
		api.FieldServer:  serverName,
		"tool":           tool,
		"cleared":        cleared,
		"released":       released,
	}, nil
}
