package aggregator

import (
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
)

// refusedCoreTool returns the answer to a core tool its provider refuses
// (api.ToolRefuser), before the approval gate: nobody is asked to approve a
// call that would be refused anyway. nil when the tool is served.
func refusedCoreTool(toolName string) *mcp.CallToolResult {
	name := strings.TrimPrefix(toolName, "core_")
	if !strings.HasPrefix(name, "mcpserver_") {
		return nil
	}
	refuser, ok := api.GetMCPServerManager().(api.ToolRefuser)
	if !ok {
		return nil
	}
	if refused := refuser.RefusedTool(name); refused != nil {
		return convertToMCPResult(refused)
	}
	return nil
}
