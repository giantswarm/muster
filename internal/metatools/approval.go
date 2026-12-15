package metatools

import (
	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/toolset"

	"github.com/mark3labs/mcp-go/mcp"
)

// approvalOf returns the effective approval the aggregator recorded on the
// tool for the caller; nil for a tool that carries none (a workflow).
func approvalOf(tool mcp.Tool) *api.ToolApproval {
	approval, ok := api.ToolApprovalOf(tool)
	if !ok {
		return nil
	}
	return &approval
}

// connectorServers returns the MCPServers whose approval settings apply to a
// server tool: its server, or the members of a family tool. Nil for
// workflows and core tools.
func connectorServers(tool mcp.Tool) []string {
	if toolset.KindOf(tool) != toolset.KindEntryTool {
		return nil
	}
	origin, ok := toolset.ToolOriginOf(tool)
	if !ok {
		return nil
	}
	if len(origin.Servers) > 0 {
		return origin.Servers
	}
	if origin.Server == "" {
		return nil
	}
	return []string{origin.Server}
}

// governanceMode is the mode a client is shown: governed when the governed
// entries apply, whatever the reason.
func governanceMode() string { return api.GetGovernance().ModeName() }
