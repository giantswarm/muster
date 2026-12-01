package testing

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// TestToolMCPTask sends an MCP tasks request (revision 2025-11-25) as the
// current user's client and answers its result: a task-augmented call of a
// tool through call_tool (method "call", with tool and arguments), or
// tasks/get, tasks/result and tasks/cancel of task_id, or tasks/list
// (methods "get", "result", "cancel", "list"). mcp-go's client sends none
// of them itself.
const TestToolMCPTask = "test_mcp_task"

// rawRequester sends a JSON-RPC request on a client's connection.
type rawRequester interface {
	Request(ctx context.Context, method string, params interface{}) (json.RawMessage, error)
}

// taskRequestIDs numbers the requests test_mcp_task sends, far from the
// client's own.
var taskRequestIDs atomic.Int64

func init() { taskRequestIDs.Store(1 << 40) }

// Request implements rawRequester.
func (c *mcpTestClient) Request(ctx context.Context, method string, params interface{}) (json.RawMessage, error) {
	holder, ok := c.client.(interface{ GetTransport() transport.Interface })
	if !ok {
		return nil, fmt.Errorf("the client sends no raw requests")
	}
	resp, err := holder.GetTransport().SendRequest(ctx, transport.JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(taskRequestIDs.Add(1)), Method: method, Params: params,
	})
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("%s: %s (code %d)", method, resp.Error.Message, resp.Error.Code)
	}
	return resp.Result, nil
}

// handleMCPTask handles test_mcp_task.
func (h *TestToolsHandler) handleMCPTask(ctx context.Context, client MCPTestClient, args map[string]interface{}) (interface{}, error) {
	requester, ok := client.(rawRequester)
	if !ok || client == nil {
		return nil, fmt.Errorf("no MCP client that sends raw requests")
	}
	method, _ := args["method"].(string)
	taskID, _ := args["task_id"].(string)
	var (
		rpcMethod string
		params    interface{}
	)
	switch method {
	case "call":
		tool, _ := args["tool"].(string)
		if tool == "" {
			return nil, fmt.Errorf("tool is required for method call")
		}
		rpcMethod = string(mcp.MethodToolsCall)
		params = map[string]interface{}{
			"name":      "call_tool",
			"arguments": map[string]interface{}{"name": tool, "arguments": args["arguments"]},
			"task":      map[string]interface{}{},
		}
	case "get", "result", "cancel":
		if taskID == "" {
			return nil, fmt.Errorf("task_id is required for method %s", method)
		}
		rpcMethod, params = "tasks/"+method, map[string]interface{}{"taskId": taskID}
	case "list":
		rpcMethod, params = string(mcp.MethodTasksList), map[string]interface{}{}
	default:
		return nil, fmt.Errorf("method must be call, get, result, cancel or list, got %q", method)
	}
	raw, err := requester.Request(ctx, rpcMethod, params)
	if err != nil {
		return nil, err
	}
	var result map[string]interface{}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("%s answered no object: %w", rpcMethod, err)
	}
	return result, nil
}
