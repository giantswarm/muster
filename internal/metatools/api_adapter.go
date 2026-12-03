package metatools

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/toolset"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
)

// Adapter connects the metatools package to the central API layer.
// It implements the api.MetaToolsHandler interface by delegating to
// an underlying data provider (typically the aggregator).
//
// The Adapter follows the API service locator pattern, allowing the
// metatools package to be registered during application initialization
// and accessed by handlers through the api.GetMetaTools() function.
type Adapter struct {
	provider *Provider
}

// AdapterOption configures the adapter's provider.
type AdapterOption func(*Provider)

// WithPresets makes the meta-tools resolve toolsets against the given preset
// registry (built-ins plus the installation's toolsetPresets). Without it
// only the built-in presets are known.
func WithPresets(presets *toolset.Registry) AdapterOption {
	return func(p *Provider) {
		if presets != nil {
			p.presets = presets
		}
	}
}

// WithServerLabels supplies the per-request MCPServer label lookup the label:
// preset selector resolves through (#1168). The source is invoked once per
// meta-tool call and the lookup it returns is consulted lazily, so requests
// whose presets carry no label rule never list the MCPServers.
func WithServerLabels(source ServerLabelsSource) AdapterOption {
	return func(p *Provider) {
		p.serverLabels = source
	}
}

// NewAdapter creates a new metatools adapter instance.
// The adapter manages the metatools provider and handles registration
// with the API layer.
//
// Returns:
//   - *Adapter: A new adapter instance ready for registration
func NewAdapter(opts ...AdapterOption) *Adapter {
	provider := NewProvider()
	for _, opt := range opts {
		opt(provider)
	}
	return &Adapter{
		provider: provider,
	}
}

// Register registers the adapter with the API layer.
// This makes the metatools functionality available through api.GetMetaTools().
//
// This method should be called during application initialization after
// the aggregator has been set up.
func (a *Adapter) Register() {
	api.RegisterMetaTools(a)
	api.RegisterPresetSelector(a.provider.presetSelects)
	api.RegisterToolsetGate(a)
	logging.Debug("metatools", "Adapter registered with API layer")
}

// GetProvider returns the underlying metatools provider.
// This allows access to provider functionality for direct use.
//
// Returns:
//   - *Provider: The metatools provider instance
func (a *Adapter) GetProvider() *Provider {
	return a.provider
}

// GetTools returns metadata for all meta-tools this package offers.
// This implements the api.ToolProvider interface for tool discovery.
//
// Returns:
//   - []api.ToolMetadata: List of all meta-tools provided
func (a *Adapter) GetTools() []api.ToolMetadata {
	return a.provider.GetTools()
}

// ExecuteTool executes a specific meta-tool by name with the provided arguments.
// This implements the api.ToolProvider interface for tool execution.
//
// Args:
//   - ctx: Context for the operation
//   - toolName: The name of the meta-tool to execute
//   - args: Arguments for the tool execution
//
// Returns:
//   - *api.CallToolResult: The result of the tool execution
//   - error: Error if the tool doesn't exist or execution fails
func (a *Adapter) ExecuteTool(ctx context.Context, toolName string, args map[string]interface{}) (*api.CallToolResult, error) {
	return a.provider.ExecuteTool(ctx, toolName, args)
}

// Below are the MetaToolsHandler interface implementations.
// These methods delegate to the MetaToolsDataProvider (typically the aggregator)
// to access tools, resources, and prompts.

// getDataProvider retrieves the data provider from the API layer.
// Returns an error if no data provider is registered.
func (a *Adapter) getDataProvider() (api.MetaToolsDataProvider, error) {
	provider := api.GetMetaToolsDataProvider()
	if provider == nil {
		return nil, fmt.Errorf("meta-tools data provider not available")
	}
	return provider, nil
}

// ListTools returns all available tools for the current session.
// This delegates to the data provider (aggregator) which handles session-scoped
// tool visibility for OAuth-protected servers.
func (a *Adapter) ListTools(ctx context.Context) ([]mcp.Tool, error) {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "ListTools: %v", err)
		return []mcp.Tool{}, nil
	}

	tools := provider.ListToolsForContext(ctx)
	logging.Debug("metatools", "ListTools: returning %d tools", len(tools))
	return tools, nil
}

// CallTool executes a tool by name with the provided arguments.
// This delegates to the data provider (aggregator) for tool execution.
func (a *Adapter) CallTool(ctx context.Context, name string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "CallTool: %v", err)
		return &mcp.CallToolResult{
			Content: []mcp.Content{mcp.TextContent{
				Type: "text",
				Text: fmt.Sprintf("Meta-tools data provider not available: %v", err),
			}},
			IsError: true,
		}, nil
	}

	logging.Debug("metatools", "CallTool: calling tool %s with args: %s", name, logging.KeyNames(args))
	result, err := provider.CallToolInternal(ctx, name, args)
	if err != nil {
		// call_tool exposes the gate's reason and kind on the MCP result.
		if refusal, ok := errors.AsType[*api.OrganizationPrincipalCallRefusal](err); ok {
			return nil, refusal
		}
		// call_tool reports a caller whose token cannot authenticate as an
		// undispatched refusal with structuredContent.status unauthenticated,
		// which needs the typed error.
		if _, ok := errors.AsType[*api.CallerAuthenticationError](err); ok {
			return nil, err
		}
		logging.Error("metatools", err, "CallTool failed for %s", name)
		return &mcp.CallToolResult{
			Content: []mcp.Content{mcp.TextContent{
				Type: "text",
				Text: fmt.Sprintf("Tool execution failed: %v", err),
			}},
			IsError: true,
		}, nil
	}

	return result, nil
}

// ListResources returns all available resources for the current session.
// This delegates to the data provider (aggregator) which handles session-scoped
// resource visibility for OAuth-protected servers.
func (a *Adapter) ListResources(ctx context.Context) ([]api.ResourceOrigin, error) {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "ListResources: %v", err)
		return []api.ResourceOrigin{}, nil
	}

	resources := provider.ListResourcesForContext(ctx)
	logging.Debug("metatools", "ListResources: returning %d resources", len(resources))
	return resources, nil
}

// GetResource retrieves the contents of a resource by URI.
// This delegates to the data provider (aggregator) for resource access.
//
// A failed read is reported as an error rather than as empty contents: an
// unreadable resource and a resource that is genuinely empty are different
// answers, and collapsing them hides real failures -- an ambiguous URI, a
// disconnected backend -- behind a blank but apparently successful response.
func (a *Adapter) GetResource(ctx context.Context, uri, serverName string) (*mcp.ReadResourceResult, error) {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "GetResource: %v", err)
		return nil, err
	}

	logging.Debug("metatools", "GetResource: reading resource %s", uri)
	result, err := provider.ReadResource(ctx, uri, serverName)
	if err != nil {
		logging.Error("metatools", err, "GetResource failed for %s", uri)
		return nil, err
	}

	return result, nil
}

// ListPrompts returns all available prompts for the current session.
// This delegates to the data provider (aggregator) which handles session-scoped
// prompt visibility for OAuth-protected servers.
func (a *Adapter) ListPrompts(ctx context.Context) ([]api.PromptOrigin, error) {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "ListPrompts: %v", err)
		return []api.PromptOrigin{}, nil
	}

	prompts := provider.ListPromptsForContext(ctx)
	logging.Debug("metatools", "ListPrompts: returning %d prompts", len(prompts))
	return prompts, nil
}

// GetPrompt executes a prompt with the provided arguments.
// This delegates to the data provider (aggregator) for prompt execution.
//
// As with GetResource, a failed prompt fetch is reported rather than being
// flattened into an empty message list.
func (a *Adapter) GetPrompt(ctx context.Context, name string, args map[string]string) (*mcp.GetPromptResult, error) {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "GetPrompt: %v", err)
		return nil, err
	}

	logging.Debug("metatools", "GetPrompt: getting prompt %s with args: %s", name, logging.KeyNames(args))
	result, err := provider.GetPrompt(ctx, name, args)
	if err != nil {
		logging.Error("metatools", err, "GetPrompt failed for %s", name)
		return nil, err
	}

	return result, nil
}

// ListServersRequiringAuth returns a list of servers that require authentication
// for the current session. This is used by the list_tools handler to inform
// users about available servers that need authentication.
func (a *Adapter) ListServersRequiringAuth(ctx context.Context) []api.ServerAuthInfo {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "ListServersRequiringAuth: %v", err)
		return []api.ServerAuthInfo{}
	}

	return provider.ListServersRequiringAuth(ctx)
}

// ListServersConnecting names, through the data provider, the servers the
// session is still connecting to.
func (a *Adapter) ListServersConnecting(ctx context.Context) []string {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "ListServersConnecting: %v", err)
		return nil
	}
	return provider.ListServersConnecting(ctx)
}

// ConnectingOwnerOf returns, through the data provider, the server the
// session is still connecting to that could own the tool name.
func (a *Adapter) ConnectingOwnerOf(ctx context.Context, name string, args map[string]any) (string, bool) {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "ConnectingOwnerOf: %v", err)
		return "", false
	}
	return provider.ConnectingOwnerOf(ctx, name, args)
}

// SignedOutOwnerOf returns, through the data provider, the server awaiting
// the session's sign-in that a call to the name with args would be routed to.
func (a *Adapter) SignedOutOwnerOf(ctx context.Context, name string, args map[string]any) (api.ServerAuthInfo, bool) {
	provider, err := a.getDataProvider()
	if err != nil {
		logging.Warn("metatools", "SignedOutOwnerOf: %v", err)
		return api.ServerAuthInfo{}, false
	}
	return provider.SignedOutOwnerOf(ctx, name, args)
}

// AnswerSignIn starts the session's sign-in to the server through the data
// provider and runs no tool.
func (a *Adapter) AnswerSignIn(ctx context.Context, server string) (*mcp.CallToolResult, bool, error) {
	provider, err := a.getDataProvider()
	if err != nil {
		return nil, false, err
	}
	return provider.AnswerSignIn(ctx, server)
}

// presetSelects resolves an agent's preset: entry against one target, with
// the installation's presets and the request's MCPServer labels: includes
// minus excludes, as a toolset resolves it.
func (p *Provider) presetSelects(ctx context.Context, preset string, t api.AgentTarget) bool {
	ts := toolset.Toolset{Raw: []string{toolset.KindPreset + ":" + preset}, Selectors: []toolset.Selector{{Kind: toolset.KindPreset, Name: preset}}}
	entry := toolset.Entry{Name: t.Exposed}
	switch t.Kind {
	case api.AgentTargetWorkflow:
		entry.Kind = toolset.KindEntryWorkflow
	case api.AgentTargetCore:
		entry.Kind = toolset.KindEntryCore
	default:
		entry.Kind = toolset.KindEntryTool
		entry.Server = t.Server
		if t.Family != "" {
			entry.Server, entry.Servers = t.Family, []string{t.Server}
		}
	}
	if t.Tool != nil && t.Tool.Annotations.ReadOnlyHint != nil {
		entry.ReadOnly = *t.Tool.Annotations.ReadOnlyHint
	}
	res, err := p.presets.ResolveWith(ts, []toolset.Entry{entry}, p.labelsFor(ctx))
	if err != nil {
		// An unknown preset selects nothing; the entry then decides nothing
		// and the connector's setting (or the default) holds.
		return false
	}
	return res.Contains(t.Exposed)
}
