package aggregator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/metatools"
	"github.com/giantswarm/muster/v5/internal/toolset"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// createToolsFromProviders creates MCP tools to be exposed to clients.
//
// IMPORTANT: As of the server-side meta-tools migration (Issue #343), this method
// ONLY exposes meta-tools (list_tools, call_tool, describe_tool, etc.) to MCP clients.
// All other tools (workflow, service, config, etc.) are accessed ONLY through the
// call_tool meta-tool, which delegates to callCoreToolDirectly() for execution.
//
// This architecture provides:
//   - Centralized tool execution through a single call_tool endpoint
//   - Session-scoped tool visibility (tools are filtered per session)
//   - Simplified agent implementation (agents only see meta-tools)
//   - Consistent error handling and response formatting
//
// For internal tool execution (used by call_tool), see callCoreToolDirectly().
//
// Returns a slice of MCP server tools (meta-tools only) ready to be registered.
func (a *AggregatorServer) createToolsFromProviders() []mcpserver.ServerTool {
	var tools []mcpserver.ServerTool

	// Register ONLY meta-tools from the metatools provider
	// All other tools are accessed through call_tool meta-tool
	metaToolsHandler := api.GetMetaTools()
	if metaToolsHandler == nil {
		logging.Warn("Aggregator", "Meta-tools handler not available, creating temporary provider")
		// If the adapter isn't registered yet, create a temporary provider for tool definitions
		tempProvider := metatools.NewProvider()
		tools = a.createMetaToolsFromProvider(tempProvider)
	} else {
		// Use the registered adapter which also implements ToolProvider
		if provider, ok := metaToolsHandler.(api.ToolProvider); ok {
			tools = a.createMetaToolsFromProvider(provider)
		} else {
			logging.Warn("Aggregator", "Meta-tools handler does not implement ToolProvider")
		}
	}

	return tools
}

// createMetaToolsFromProvider creates MCP tools from a meta-tools provider.
// This helper extracts tool definitions and creates handlers for meta-tools.
func (a *AggregatorServer) createMetaToolsFromProvider(provider api.ToolProvider) []mcpserver.ServerTool {
	var tools []mcpserver.ServerTool

	for _, toolMeta := range provider.GetTools() {
		// Meta-tools don't get prefixed - they use their original names
		toolName := toolMeta.Name

		tool := mcpserver.ServerTool{
			Tool: mcp.Tool{
				Name:        toolName,
				Description: toolMeta.Description,
				InputSchema: api.InputSchemaFromArgs(toolMeta.Args),
			},
			Handler: a.createMetaToolHandler(provider, toolMeta.Name),
		}
		applyToolAnnotations(&tool.Tool, toolMeta.Annotations)
		if toolName == "call_tool" {
			// A call of a workflow tool may be a task: its run goes on
			// without the caller (workflow_tasks.go).
			tool.Tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
		}

		tools = append(tools, tool)
	}

	logging.Debug("Aggregator", "Created %d meta-tools from provider", len(tools))
	return tools
}

// createMetaToolHandler creates an MCP handler for a meta-tool.
// Meta-tools are executed directly through the provider without name prefixing.
//
// A core tool a client calls directly, not through call_tool, runs here and
// never reaches CallToolInternal, so this is where its dispatch line is
// written; the meta-tools themselves (call_tool, list_tools, …) get none,
// the tool they run writes its own.
func (a *AggregatorServer) createMetaToolHandler(provider api.ToolProvider, toolName string) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (res *mcp.CallToolResult, err error) {
		if a.isCoreToolByName(toolName) {
			start := time.Now()
			defer func() { logDispatch(ctx, "", toolName, start, res, err) }()
		}

		// Extract arguments from MCP request format
		args := make(map[string]any)
		if req.Params.Arguments != nil {
			if argsMap, ok := req.Params.Arguments.(map[string]any); ok {
				args = argsMap
			}
		}

		// Execute the meta-tool through the provider
		result, err := provider.ExecuteTool(ctx, toolName, args)
		if err != nil {
			// Log the argument names only. Meta-tool arguments carry whatever the
			// caller sent -- an MCPServer spec with an Authorization header, for
			// one -- and this fires on every failed call.
			logging.Error("AggregatorMetaToolHandler", err, "Meta-tool execution failed for %s (args: %s)", toolName, logging.KeyNames(args))
			return mcp.NewToolResultError(fmt.Sprintf("Meta-tool execution failed: %v", err)), nil
		}

		// Convert API result to MCP result format
		return convertToMCPResult(result), nil
	}
}

// mapWorkflowToolName rewrites a workflow provider's internal tool name to the
// user-facing name advertised to MCP clients.
//
// The workflow adapter exposes two kinds of tools:
//   - Management tools named "workflow_<verb>" (e.g. "workflow_list"). These
//     are advertised with the standard "core_" prefix → "core_workflow_<verb>".
//   - Execution tools named "action_<workflow-name>". Per the muster
//     architecture, these are advertised to clients as
//     "workflow_<workflow-name>" (no "core_" prefix). The aggregator's
//     callCoreToolDirectly performs the inverse mapping when routing calls.
func mapWorkflowToolName(name string) string {
	const corePrefix = "core_"
	const workflowActionPrefix = "action_"
	const workflowExecPrefix = "workflow_"

	if workflowName, ok := strings.CutPrefix(name, workflowActionPrefix); ok {
		return workflowExecPrefix + workflowName
	}
	return corePrefix + name
}

// coreTools returns the core tools of every provider as exposed tools, from
// the core catalogue (see coreCatalogue), with the step tools of each
// workflow execution tool for deriveWorkflowReadOnlyHints.
func (a *AggregatorServer) coreTools() ([]mcp.Tool, map[string][]string) {
	return a.core.get(a.buildCoreTools)
}

// buildCoreTools collects all core tools from all internal providers
// and returns them as MCP tools with the core_ prefix, together with the
// tools each workflow execution tool's steps call, keyed by exposed name.
//
// This is what ListToolsForContext adds to a session's server tools in
// the tool listings returned by the list_tools meta-tool. The core tools include:
//   - core_workflow_* tools (workflow management)
//   - core_service_* tools (service lifecycle management)
//   - core_config_* tools (configuration management)
//   - core_mcpserver_* tools (MCP server management)
//   - core_events tool (event management)
//   - core_auth_* tools (authentication operations)
//
// Each tool is prefixed with "core_" to distinguish it from MCP server tools
// which are prefixed with "x_<server>_".
//
// Workflow execution tools are a special case: per the muster architecture,
// they are exposed to clients as "workflow_<workflow-name>" (without the
// "core_" prefix). Internally the workflow provider names these tools
// "action_<workflow-name>"; this function rewrites them so the user-facing
// surface matches the spec. See callCoreToolDirectly for the inverse mapping
// that routes execution requests back to the provider.
//
// Building asks every provider for its tools, which for the workflow
// provider is a list of every workflow definition; callers read the result
// through coreTools, which keeps it until a definition changes.
func (a *AggregatorServer) buildCoreTools() ([]mcp.Tool, map[string][]string) {
	var tools []mcp.Tool
	steps := map[string][]string{}
	const corePrefix = "core_"

	// Helper to add tools from a provider, with optional name remapping.
	addToolsFromProvider := func(handler any, remap func(string) string) {
		if handler == nil {
			return
		}
		if provider, ok := handler.(api.ToolProvider); ok {
			for _, toolMeta := range provider.GetTools() {
				name := corePrefix + toolMeta.Name
				if remap != nil {
					name = remap(toolMeta.Name)
				}
				tool := mcp.Tool{
					Name:        name,
					Description: toolMeta.Description,
					InputSchema: api.InputSchemaFromArgs(toolMeta.Args),
				}
				api.RegisterSensitiveToolArgs(name, toolMeta.Args)
				// The provider's classification of the tool (read-only,
				// destructive, ...) travels on the exposed tool exactly like
				// a downstream server's annotations, so the read-only toolset
				// preset and the meta-tools treat core tools alike. Workflow
				// execution tools declare none: their hint is derived from
				// their steps (deriveWorkflowReadOnlyHints).
				applyToolAnnotations(&tool, toolMeta.Annotations)
				// Stash discovery labels (e.g. Workflow CRD labels) in _meta so
				// the filter_tools discovery tier can facet on them in-process.
				// list_tools / describe_tool ignore _meta, so this is invisible
				// to callers that do not opt into label-faceted discovery.
				if len(toolMeta.Labels) > 0 {
					labels := make(map[string]string, len(toolMeta.Labels))
					maps.Copy(labels, toolMeta.Labels)
					tool.Meta = &mcp.Meta{
						AdditionalFields: map[string]any{api.MetaKeyLabels: labels},
					}
				}
				// Record what kind of tool this is so the meta-tools can
				// report it and toolsets can select workflows and core tools
				// apart from server tools.
				kind := toolset.OriginKindCore
				if strings.HasPrefix(name, "workflow_") {
					kind = toolset.OriginKindWorkflow
				}
				toolset.SetToolOrigin(&tool, toolset.ToolOrigin{Kind: kind})
				if kind == toolset.OriginKindWorkflow {
					steps[name] = append([]string(nil), toolMeta.StepTools...)
					// call_tool runs a workflow as a task when asked to.
					tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
				}
				tools = append(tools, tool)
			}
		}
	}

	// Workflow provider needs special handling: workflow execution tools
	// (named "action_<workflow-name>" internally) must be advertised as
	// "workflow_<workflow-name>" without the "core_" prefix. Management
	// tools (e.g. "workflow_list") keep the standard "core_" prefix.
	addToolsFromProvider(api.GetWorkflow(), mapWorkflowToolName)

	// Other core providers use the default "core_" prefix only.
	otherProviders := []any{
		api.GetServiceManager(),
		api.GetConfigHandler(),
		api.GetMCPServerManager(),
		api.GetEventManager(),
		api.GetApprovalTools(),
	}

	for _, provider := range otherProviders {
		addToolsFromProvider(provider, nil)
	}

	// Auth tools - these are defined locally in the aggregator package
	// since AuthToolProvider doesn't implement the ToolProvider interface
	authTools := []mcp.Tool{
		{
			Name:        corePrefix + "auth_login",
			Description: "Authenticate to an OAuth-protected MCP server, or grant a provider App (app) once for all servers receiving its grant",
			// Read-only: the call issues a sign-in link for the caller and
			// changes nothing on the platform; the grant that follows lands
			// in the caller's own session. Open world: it reaches the
			// server's authorization server. Read-only agents therefore keep
			// the ability to connect SSO-protected servers as the person.
			Annotations: api.MCPToolAnnotation(api.ReadOnlyAnnotations().OpenWorld(true)),
			InputSchema: mcp.ToolInputSchema{
				Type: "object",
				Properties: map[string]any{
					resourceServerArg: map[string]any{
						"type":        "string",
						"description": "Name of the MCP server to authenticate to; set server or app",
					},
					providerAppArg: map[string]any{
						"type":        "string",
						"description": "Name of the provider App to grant (a provider instance, e.g. github or gitlab); set server or app",
					},
					"reset_client_registration": map[string]any{
						"type":               "boolean",
						api.FieldDescription: "Register muster's client anew first (RFC 7591); only when sign-ins fail with invalid_client. Other users may have to sign in again.",
					},
					api.ExactAuthServerArg: map[string]any{
						"type":               string(api.ArgTypeBoolean),
						api.FieldDescription: "Treat server as an exact key when retrying or acting on a previously selected server.",
					},
				},
			},
		},
		{
			Name: corePrefix + "auth_status",
			Description: "Read your authentication state for one MCP server or all visible servers.\n\n" +
				"With auth_urls, also the sign-in link that starts each missing grant.",
			// Read-only like core_auth_login: the links it issues change
			// nothing on the platform until the person completes them in
			// their own session. Open world: it reaches the authorization
			// servers.
			Annotations: api.MCPToolAnnotation(api.ReadOnlyAnnotations().OpenWorld(true)),
			InputSchema: mcp.ToolInputSchema{
				Type: "object",
				Properties: map[string]any{
					resourceServerArg: map[string]any{
						"type":               string(api.ArgTypeString),
						api.FieldDescription: "Show status for this MCP server only, by bare name or full key.",
					},
					authURLsArg: map[string]any{
						"type":               "boolean",
						api.FieldDescription: "Also issue the sign-in link (auth_url) of each server in auth_required or reauth_required; links are yours alone and expire in minutes.",
					},
				},
			},
		},
		{
			Name:        corePrefix + "auth_logout",
			Description: "Log out from an OAuth-protected MCP server, or disconnect a provider App (app): its grant is dropped and revoked",
			// A write: it discards the caller's stored grant for the server
			// (idempotent, nothing else is touched), so it stays outside the
			// read-only preset.
			Annotations: api.MCPToolAnnotation(api.WriteAnnotations(false, true)),
			InputSchema: mcp.ToolInputSchema{
				Type: "object",
				Properties: map[string]any{
					"server": map[string]any{
						"type":        "string",
						"description": "Name of the MCP server to log out from; set server or app",
					},
					api.ExactAuthServerArg: map[string]any{
						"type":               string(api.ArgTypeBoolean),
						api.FieldDescription: "Treat server as an exact key when acting on a previously selected server.",
					},
					providerAppArg: map[string]any{
						"type":        "string",
						"description": "Name of the provider App to disconnect; set server or app",
					},
				},
			},
		},
	}
	for i := range authTools {
		toolset.SetToolOrigin(&authTools[i], toolset.ToolOrigin{Kind: toolset.OriginKindCore})
	}
	tools = append(tools, authTools...)

	logging.Debug("Aggregator", "Collected %d core tools from providers", len(tools))
	return tools, steps
}

// applyToolAnnotations sets the provider's declared annotations on tool;
// a tool whose provider declares none is left untouched.
func applyToolAnnotations(tool *mcp.Tool, a *api.ToolAnnotations) {
	if a == nil {
		return
	}
	tool.Annotations = api.MCPToolAnnotation(a)
}

// convertToMCPResult converts an internal tool result to MCP format.
//
// This function handles the conversion from the internal CallToolResult format
// to the MCP CallToolResult format. It processes different types of content:
//   - String content is converted directly to MCP text content
//   - MCP content items (e.g. call_tool's native images) pass through unchanged
//   - Other non-string content is marshaled to JSON and converted to text content
//   - Error status is preserved in the result
//
// This allows tools to return various types of data while ensuring compatibility
// with MCP clients that expect specific content formats.
//
// Args:
//   - result: Internal tool result from the tool provider
//
// Returns an MCP-compatible tool result with properly formatted content.
func convertToMCPResult(result *api.CallToolResult) *mcp.CallToolResult {
	mcpContent := make([]mcp.Content, len(result.Content))

	for i, content := range result.Content {
		if text, ok := content.(string); ok {
			mcpContent[i] = mcp.NewTextContent(text)
		} else if native, ok := content.(mcp.Content); ok {
			mcpContent[i] = native
		} else {
			// Marshal non-string content to JSON for MCP compatibility
			jsonBytes, _ := json.Marshal(content)
			mcpContent[i] = mcp.NewTextContent(string(jsonBytes))
		}
	}

	mcpResult := &mcp.CallToolResult{
		Content:           mcpContent,
		IsError:           result.IsError,
		StructuredContent: result.StructuredContent,
	}
	if len(result.Meta) > 0 {
		mcpResult.Meta = &mcp.Meta{AdditionalFields: result.Meta}
	}
	return mcpResult
}
