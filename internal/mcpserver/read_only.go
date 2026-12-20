package mcpserver

import (
	"github.com/giantswarm/muster/v5/internal/api"
)

// SetReadOnly makes the core_mcpserver_* tools that write refuse with
// message, and hides them from GetTools: MCPServer objects are written by
// something else (config.CoreToolsConfig). A tool writes unless its
// annotations say readOnlyHint, so a write tool added later is refused too.
func (a *Adapter) SetReadOnly(message string) {
	a.readOnlyMessage = message
}

// GetTools returns the tools this provider offers: without the tools that
// write while the adapter is read-only.
func (a *Adapter) GetTools() []api.ToolMetadata {
	tools := a.allTools()
	if a.readOnlyMessage == "" {
		return tools
	}
	served := make([]api.ToolMetadata, 0, len(tools))
	for _, tool := range tools {
		if !writes(tool) {
			served = append(served, tool)
		}
	}
	return served
}

// RefusedTool implements api.ToolRefuser: the refusal of a tool that writes
// while the adapter is read-only, nil otherwise.
func (a *Adapter) RefusedTool(toolName string) *api.CallToolResult {
	if a.readOnlyMessage == "" {
		return nil
	}
	for _, tool := range a.allTools() {
		if tool.Name == toolName && writes(tool) {
			refused, _ := simpleError("core_" + toolName + " is turned off on this installation. " + a.readOnlyMessage)
			return refused
		}
	}
	return nil
}

func writes(tool api.ToolMetadata) bool {
	return tool.Annotations == nil || tool.Annotations.ReadOnlyHint == nil || !*tool.Annotations.ReadOnlyHint
}
