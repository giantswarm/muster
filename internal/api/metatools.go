package api

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
)

// MetaToolsDataProvider provides data access for meta-tools.
// This interface is implemented by the aggregator and used by the metatools
// adapter to access tools, resources, and prompts from the aggregated servers.
//
// The interface is designed to support session-scoped visibility, where different
// sessions may see different tools based on their authentication state (OAuth).
// Context is used to pass session information for proper scoping.
type MetaToolsDataProvider interface {
	// ListToolsForContext returns all available tools for the current session context.
	// The returned tools are session-aware based on authentication state.
	//
	// Args:
	//   - ctx: Context containing session information
	//
	// Returns:
	//   - []mcp.Tool: List of available tools for the session
	ListToolsForContext(ctx context.Context) []mcp.Tool

	// CallToolInternal executes a tool by name with the provided arguments.
	// This bypasses the MCP protocol layer and calls tools directly.
	//
	// Args:
	//   - ctx: Context for the operation
	//   - name: Name of the tool to execute
	//   - args: Arguments to pass to the tool
	//
	// Returns:
	//   - *mcp.CallToolResult: The result of the tool execution
	//   - error: Error if execution fails
	CallToolInternal(ctx context.Context, name string, args map[string]interface{}) (*mcp.CallToolResult, error)

	// ListResourcesForContext returns all available resources for the current session context.
	// The returned resources are session-aware based on authentication state.
	//
	// Args:
	//   - ctx: Context containing session information
	//
	// Returns:
	//   - []ResourceOrigin: Available resources for the session, each tagged with its source server
	ListResourcesForContext(ctx context.Context) []ResourceOrigin

	// ReadResource retrieves the contents of a resource by URI.
	//
	// Args:
	//   - ctx: Context for the operation
	//   - uri: URI of the resource to retrieve
	//
	// Returns:
	//   - *mcp.ReadResourceResult: The resource contents
	//   - error: Error if retrieval fails
	ReadResource(ctx context.Context, uri, serverName string) (*mcp.ReadResourceResult, error)

	// ListPromptsForContext returns all available prompts for the current session context.
	// The returned prompts are session-aware based on authentication state.
	//
	// Args:
	//   - ctx: Context containing session information
	//
	// Returns:
	//   - []PromptOrigin: Available prompts for the session, each tagged with its source server
	ListPromptsForContext(ctx context.Context) []PromptOrigin

	// GetPrompt executes a prompt with the provided arguments.
	//
	// Args:
	//   - ctx: Context for the operation
	//   - name: Name of the prompt to execute
	//   - args: Arguments to pass to the prompt (as string values)
	//
	// Returns:
	//   - *mcp.GetPromptResult: The prompt result with messages
	//   - error: Error if execution fails
	GetPrompt(ctx context.Context, name string, args map[string]string) (*mcp.GetPromptResult, error)

	// ListServersRequiringAuth returns a list of servers that require authentication
	// for the current session. This enables the list_tools meta-tool to inform users
	// about servers that are available but require authentication before their tools
	// become visible.
	//
	// Args:
	//   - ctx: Context containing session information
	//
	// Returns:
	//   - []ServerAuthInfo: List of servers requiring authentication
	ListServersRequiringAuth(ctx context.Context) []ServerAuthInfo

	// ListServersConnecting names the servers the caller may see that its
	// session is still connecting to: a tool listing that names one is
	// incomplete, and listing again once it is gone shows its tools.
	ListServersConnecting(ctx context.Context) []string

	// ConnectingOwnerOf returns the server the session is still connecting
	// to that could own the exposed tool name. ok is false when none is.
	ConnectingOwnerOf(ctx context.Context, name string, args map[string]any) (server string, ok bool)

	// SignedOutOwnerOf returns the server awaiting the session's sign-in
	// that a call to the exposed tool name with args would be routed to: the
	// member a family call's instance argument selects, else the server whose
	// tool prefix is the longest the name carries. ok is false when that
	// server is not awaiting sign-in or no single server owns the name.
	SignedOutOwnerOf(ctx context.Context, name string, args map[string]any) (owner ServerAuthInfo, ok bool)

	// AnswerSignIn starts the session's sign-in to the server and runs no
	// tool. It returns the auth_required challenge with the sign-in link, or
	// connected when a stored grant connected the session without a
	// browser; the caller then makes the call it was answering as any other.
	AnswerSignIn(ctx context.Context, server string) (result *mcp.CallToolResult, connected bool, err error)
}

// ServerAuthInfo contains information about a server requiring authentication.
// This is used to inform users which servers need authentication via core_auth_login.
type ServerAuthInfo struct {
	// Name is the server name (e.g., "kubernetes", "github")
	Name string `json:"name"`
	// Status is the current auth status (typically "auth_required")
	Status string `json:"status"`
	// AuthTool is the tool to use for authentication ("core_auth_login");
	// empty when the sign-in cannot pass for the caller's session.
	AuthTool string `json:"auth_tool,omitempty"`
	// Error says why the caller's session cannot sign in to the server,
	// worded for the person; set exactly when AuthTool is empty.
	Error string `json:"error,omitempty"`
	// ToolPrefix is the exposed prefix of the server's tools (x_<server>_,
	// or x_<family>_ for a member of a family whose tools are grouped), so a
	// caller can tell which tool names the sign-in would unlock before the
	// tools are listed.
	ToolPrefix string `json:"tool_prefix,omitempty"`
	// Family is the family the server's tools are grouped under; a call to
	// one selects the server with the family's instance argument.
	Family string `json:"family,omitempty"`
	// App is the provider App whose grant connects the caller to the server
	// (spec.auth.grantApp): core_auth_login, for the server or with
	// app=<App>, answers the App's sign-in.
	App string `json:"app,omitempty"`
}

// metaToolsDataProvider stores the registered MetaToolsDataProvider implementation.
var metaToolsDataProvider MetaToolsDataProvider

// RegisterMetaToolsDataProvider registers the data provider for meta-tools.
// This is typically the aggregator, which provides access to all tools,
// resources, and prompts from connected MCP servers.
//
// The registration is thread-safe and should be called during system initialization
// after the aggregator is created but before the metatools adapter is wired up.
//
// Args:
//   - p: MetaToolsDataProvider implementation (typically the aggregator)
//
// Thread-safe: Yes, protected by handlerMutex.
func RegisterMetaToolsDataProvider(p MetaToolsDataProvider) {
	handlerMutex.Lock()
	defer handlerMutex.Unlock()
	metaToolsDataProvider = p
}

// GetMetaToolsDataProvider returns the registered meta-tools data provider.
// This provides access to the underlying data layer (typically the aggregator)
// for listing and accessing tools, resources, and prompts.
//
// Returns nil if no provider has been registered yet.
//
// Returns:
//   - MetaToolsDataProvider: The registered provider, or nil if not registered
//
// Thread-safe: Yes, protected by handlerMutex read lock.
func GetMetaToolsDataProvider() MetaToolsDataProvider {
	handlerMutex.RLock()
	defer handlerMutex.RUnlock()
	return metaToolsDataProvider
}

// MCPServerSelectorResolver resolves a person-facing server argument through
// the registered aggregator. Stored server references use exact keys.
type MCPServerSelectorResolver interface {
	ResolveMCPServerSelector(ctx context.Context, selector string) (string, error)
}

// ServerProvidesResourcesWithoutTools checks the aggregator's capabilities
// before approval filtering. Missing capability data does not qualify.
func ServerProvidesResourcesWithoutTools(ctx context.Context, server string) bool {
	provider, ok := GetMetaToolsDataProvider().(interface {
		ServerProvidesResourcesWithoutTools(context.Context, string) bool
	})
	return ok && provider.ServerProvidesResourcesWithoutTools(ctx, server)
}

type catalogueSnapshotContextKey struct{}

// WithCatalogueSnapshot asks for cached capabilities without connecting to
// backends. Server selector checks use it before a target has been chosen.
func WithCatalogueSnapshot(ctx context.Context) context.Context {
	return context.WithValue(ctx, catalogueSnapshotContextKey{}, true)
}

// UsesCatalogueSnapshot reports whether the request must use cached capabilities.
func UsesCatalogueSnapshot(ctx context.Context) bool {
	snapshot, _ := ctx.Value(catalogueSnapshotContextKey{}).(bool)
	return snapshot
}

type selectorRefreshContextKey struct{}

// WithServerSelectorRefresh permits refreshing stale catalogue data for a
// sole visible candidate during discovery or resource selection.
func WithServerSelectorRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, selectorRefreshContextKey{}, true)
}

func AllowsServerSelectorRefresh(ctx context.Context) bool {
	return ctx.Value(selectorRefreshContextKey{}) == true
}

type resourceServerSelectorContextKey struct{}

// WithResourceServerSelector permits resource-only servers in selector scope.
func WithResourceServerSelector(ctx context.Context) context.Context {
	return context.WithValue(ctx, resourceServerSelectorContextKey{}, true)
}

// IsResourceServerSelector reports whether the scope is for a resource.
func IsResourceServerSelector(ctx context.Context) bool {
	return ctx.Value(resourceServerSelectorContextKey{}) == true
}

type resourceOnlyReadContextKey struct{}

// WithResourceOnlyRead marks a resource read that the toolset admits only
// because the selected connector exposes no tools.
func WithResourceOnlyRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, resourceOnlyReadContextKey{}, true)
}

// RequiresResourceOnlyRead reports whether the backend must still expose
// no tools when it serves this read.
func RequiresResourceOnlyRead(ctx context.Context) bool {
	required, _ := ctx.Value(resourceOnlyReadContextKey{}).(bool)
	return required
}

// ResolveMCPServerSelector translates a person-facing server argument for
// meta-tools. Without a resolver the selector is already the key.
func ResolveMCPServerSelector(ctx context.Context, selector string) (string, error) {
	resolver, ok := GetMetaToolsDataProvider().(MCPServerSelectorResolver)
	if !ok || selector == "" {
		return selector, nil
	}
	return resolver.ResolveMCPServerSelector(ctx, selector)
}

// MetaToolsHandler provides server-side meta-tool functionality for AI assistants.
// It enables tool discovery, execution, and resource/prompt access through
// a unified interface that can be used by the metatools package.
//
// The handler provides the data access layer that the metatools package
// handlers use to retrieve and manipulate tools, resources, and prompts.
// It abstracts the underlying aggregator implementation, following the
// API service locator pattern.
//
// This interface will be implemented by the aggregator or a dedicated
// adapter in a future integration issue.
type MetaToolsHandler interface {
	// Tool operations

	// ListTools returns all available tools for the current session.
	// The returned tools are session-aware based on authentication state.
	//
	// Args:
	//   - ctx: Context containing session information
	//
	// Returns:
	//   - []mcp.Tool: List of available tools
	//   - error: Error if listing fails
	ListTools(ctx context.Context) ([]mcp.Tool, error)

	// CallTool executes a tool by name with the provided arguments.
	// This is the primary interface for tool execution through meta-tools.
	//
	// Args:
	//   - ctx: Context for the operation
	//   - name: Name of the tool to execute
	//   - args: Arguments to pass to the tool
	//
	// Returns:
	//   - *mcp.CallToolResult: The result of the tool execution
	//   - error: Error if execution fails
	CallTool(ctx context.Context, name string, args map[string]interface{}) (*mcp.CallToolResult, error)

	// Resource operations

	// ListResources returns all available resources for the current session.
	// The returned resources are session-aware based on authentication state.
	//
	// Args:
	//   - ctx: Context containing session information
	//
	// Returns:
	//   - []mcp.Resource: List of available resources
	//   - error: Error if listing fails
	ListResources(ctx context.Context) ([]ResourceOrigin, error)

	// GetResource retrieves the contents of a resource by URI.
	//
	// Args:
	//   - ctx: Context for the operation
	//   - uri: URI of the resource to retrieve
	//
	// Returns:
	//   - *mcp.ReadResourceResult: The resource contents
	//   - error: Error if retrieval fails
	GetResource(ctx context.Context, uri, serverName string) (*mcp.ReadResourceResult, error)

	// Prompt operations

	// ListPrompts returns all available prompts for the current session.
	// The returned prompts are session-aware based on authentication state.
	//
	// Args:
	//   - ctx: Context containing session information
	//
	// Returns:
	//   - []mcp.Prompt: List of available prompts
	//   - error: Error if listing fails
	ListPrompts(ctx context.Context) ([]PromptOrigin, error)

	// GetPrompt executes a prompt with the provided arguments.
	//
	// Args:
	//   - ctx: Context for the operation
	//   - name: Name of the prompt to execute
	//   - args: Arguments to pass to the prompt (as string values)
	//
	// Returns:
	//   - *mcp.GetPromptResult: The prompt result with messages
	//   - error: Error if execution fails
	GetPrompt(ctx context.Context, name string, args map[string]string) (*mcp.GetPromptResult, error)

	// Server status operations

	// ListServersRequiringAuth returns a list of servers that require authentication
	// for the current session. This enables the list_tools meta-tool to inform users
	// about servers that are available but require authentication.
	//
	// Args:
	//   - ctx: Context containing session information
	//
	// Returns:
	//   - []ServerAuthInfo: List of servers requiring authentication
	ListServersRequiringAuth(ctx context.Context) []ServerAuthInfo

	// ListServersConnecting names the servers the caller may see that its
	// session is still connecting to: a tool listing that names one is
	// incomplete, and listing again once it is gone shows its tools.
	ListServersConnecting(ctx context.Context) []string

	// ConnectingOwnerOf returns the server the session is still connecting
	// to that could own the exposed tool name. ok is false when none is.
	ConnectingOwnerOf(ctx context.Context, name string, args map[string]any) (server string, ok bool)

	// SignedOutOwnerOf returns the server awaiting the session's sign-in
	// that a call to the exposed tool name with args would be routed to.
	SignedOutOwnerOf(ctx context.Context, name string, args map[string]any) (owner ServerAuthInfo, ok bool)

	// AnswerSignIn starts the session's sign-in to the server and runs no
	// tool: the auth_required challenge, or connected when a stored grant
	// connected the session.
	AnswerSignIn(ctx context.Context, server string) (result *mcp.CallToolResult, connected bool, err error)
}

// ResourceOrigin pairs an aggregated resource with the server exposing it.
//
// Tool and prompt names carry an "x_<server>_" prefix that identifies their
// origin, but resource URIs do not: ExposedResourceURI passes any URI with a
// scheme through unchanged, and MCP resource URIs always have one. Callers
// listing aggregated resources therefore cannot recover the source server from
// the URI alone, and two servers may legitimately expose the same URI. This
// type carries the attribution alongside the resource instead of encoding it
// into the identifier.
type ResourceOrigin struct {
	Resource mcp.Resource
	Server   string
}

// PromptOrigin pairs an aggregated prompt with the server exposing it.
//
// A prompt name is prefixed, but with the server's *configured* tool prefix
// (spec.toolPrefix) rather than its name -- a server named "mcp-pro"
// with prefix "pro" exposes "x_pro_<name>". Deriving the source server by
// matching the server name against the exposed name therefore fails for every
// server whose prefix differs from its name, which is the common case. Carry
// the attribution explicitly instead, as ResourceOrigin does.
type PromptOrigin struct {
	Prompt mcp.Prompt
	Server string
}

// ToolsetServerScope is implemented by the meta-tools handler: it tells which
// MCP servers the toolsets bounding a request admit, so server listings show
// no server whose tools the request cannot reach.
type ToolsetServerScope interface {
	// ToolsetServers returns, for a request bounded by a toolset, whether a
	// server is admitted. scoped is false for a request no toolset bounds. An
	// error means the toolset could not be resolved; callers admit nothing.
	ToolsetServers(ctx context.Context) (admits func(server string) bool, scoped bool, err error)

	// ToolsetCoreTools reports, for a request bounded by a toolset, whether
	// the toolsets resolve at least one of muster's core tools. scoped and
	// err are as for ToolsetServers.
	ToolsetCoreTools(ctx context.Context) (resolves bool, scoped bool, err error)
}

// ToolsetServers answers ToolsetServerScope through the registered meta-tools
// handler; without one no toolset narrows the request.
func ToolsetServers(ctx context.Context) (admits func(server string) bool, scoped bool, err error) {
	scope, ok := GetMetaTools().(ToolsetServerScope)
	if !ok {
		return nil, false, nil
	}
	return scope.ToolsetServers(ctx)
}

// ToolsetShows returns whether the toolsets bounding the request admit a
// server, and whether any toolset bounds it: every server for a request no
// toolset bounds, none when the toolset cannot be resolved.
func ToolsetShows(ctx context.Context) (shows func(server string) bool, scoped bool) {
	admits, scoped, err := ToolsetServers(ctx)
	switch {
	case !scoped:
		return func(string) bool { return true }, false
	case err != nil:
		return func(string) bool { return false }, true
	default:
		return admits, true
	}
}

// ToolsetShowsCore reports whether the toolsets bounding the request show
// muster's own services: always for a request no toolset bounds, when they
// resolve at least one core tool otherwise, and never when the toolset cannot
// be resolved.
func ToolsetShowsCore(ctx context.Context) bool {
	scope, ok := GetMetaTools().(ToolsetServerScope)
	if !ok {
		return true
	}
	resolves, scoped, err := scope.ToolsetCoreTools(ctx)
	if !scoped {
		return true
	}
	return err == nil && resolves
}
