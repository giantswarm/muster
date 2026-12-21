package api

import (
	"time"

	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
)

// ToolCaller implements tool calling interfaces using the API layer.
// It serves as an adapter that allows different subsystems (e.g. workflows)
// to call tools through the aggregator without directly coupling to the aggregator implementation.
// This follows the service locator pattern to maintain architectural boundaries.
//
// It exposes only tool execution (CallTool / CallToolInternal). Tool-availability
// checks live on ToolChecker; consumers that need them depend on ToolChecker
// directly.
type ToolCaller struct{}

// NewToolCaller creates a new API-based tool caller instance.
// The returned ToolCaller uses the API service locator pattern to access
// aggregator functionality without direct coupling to implementations.
//
// Returns:
//   - *ToolCaller: A new tool caller instance
func NewToolCaller() *ToolCaller {
	return &ToolCaller{}
}

// AggregatorHandler provides aggregator-specific functionality for managing MCP server tools
// It acts as the central coordinator for tool availability, execution,
// and tool management across all registered MCP servers.
type AggregatorHandler interface {
	// GetServiceData returns runtime data and configuration information about the aggregator service.
	// This includes connection details, registered servers, and operational metrics.
	//
	// Returns:
	//   - map[string]interface{}: Service-specific data and metadata
	GetServiceData() map[string]interface{}

	// GetEndpoint returns the network endpoint where the aggregator is accessible.
	// This is typically used for client connections and service discovery.
	//
	// Returns:
	//   - string: The network endpoint (e.g., "localhost" or IP address)
	GetEndpoint() string

	// GetPort returns the network port where the aggregator is listening.
	// This is used in conjunction with GetEndpoint for complete connection information.
	//
	// Returns:
	//   - int: The port number where the aggregator service is accessible
	GetPort() int

	// CallTool executes a tool through the aggregator and returns a structured result.
	// This method provides the primary interface for external tool execution with
	// result formatting suitable for API responses.
	//
	// Args:
	//   - ctx: Context for request cancellation and timeout control
	//   - toolName: The name of the tool to execute
	//   - args: Arguments to pass to the tool as key-value pairs
	//
	// Returns:
	//   - *CallToolResult: Structured result containing tool output and metadata
	//   - error: nil on success, or an error if the tool call fails
	CallTool(ctx context.Context, toolName string, args map[string]interface{}) (*CallToolResult, error)

	// CallToolInternal executes a tool and returns the raw MCP result.
	// This method is used internally by workflow and other subsystems that need
	// direct access to the underlying MCP tool result format.
	//
	// Args:
	//   - ctx: Context for request cancellation and timeout control
	//   - toolName: The name of the tool to execute
	//   - args: Arguments to pass to the tool as key-value pairs
	//
	// Returns:
	//   - *mcp.CallToolResult: Raw MCP tool result
	//   - error: nil on success, or an error if the tool call fails
	CallToolInternal(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error)

	// IsToolAvailable checks whether a specific tool is currently available for execution.
	// This is used for validation before attempting tool calls.
	//
	// Args:
	//   - toolName: The name of the tool to check
	//
	// Returns:
	//   - bool: true if the tool is available, false otherwise
	IsToolAvailable(toolName string) bool

	// MissingToolsForSession returns, from toolNames, the subset that is not
	// available for the calling session. Unlike IsToolAvailable, it resolves
	// SSO / auth-protected family tools against the session's accessible tool
	// set (the per-subject capabilities in the CapabilityStore), so availability
	// does not depend on whether the session called list_tools first. The
	// session tool set is resolved once, so checking many tools is cheap.
	//
	// Args:
	//   - ctx: Context carrying the session identity
	//   - toolNames: The names of the tools to check
	//
	// Returns:
	//   - []string: The deduplicated, input-ordered tool names that are unavailable
	MissingToolsForSession(ctx context.Context, toolNames []string) []string

	// GetAvailableTools returns a list of all currently available tool names.
	// This is used for tool discovery and validation.
	//
	// Returns:
	//   - []string: Slice of available tool names (empty if no tools available)
	GetAvailableTools() []string

	// ServerHasTools reports whether the server registered under name (its
	// key, see MCPServerKey) lists at least one tool in the registry. It
	// decides on the registry entry, not on a tool name, so it holds whatever
	// prefix the server's tools are exposed under. A server that waits for a
	// sign-in lists none.
	ServerHasTools(name string) bool

	// UpdateCapabilities triggers a refresh of the aggregator's capability information.
	// This should be called when MCP servers are added, removed, or their tools change.
	UpdateCapabilities()

	// RegisterServerPendingAuth registers a server that requires OAuth
	// authentication before its tools can be exposed. Per ADR-008, no
	// synthetic authentication tools are created — users authenticate via
	// core_auth_login.
	//
	// AuthConfig within registration may be nil; in either case the server
	// is flagged as requiring per-session authentication.
	RegisterServerPendingAuth(registration PendingAuthRegistration) error

	// DeregisterServer removes a server from the aggregator, along with its
	// cached capabilities, per-session auth state and pooled connections.
	//
	// Deregistration is otherwise driven by service state-change events, which
	// deliberately leave servers in auth_required state registered so a server
	// waiting for OAuth keeps its pending-auth entry. Removing the service
	// itself therefore has to say so explicitly.
	//
	// Returns an error if the server is not registered.
	DeregisterServer(name string) error

	// InvalidateServerAuth retires a registration whose credential selection
	// changed, preserving stored grants while the backend reconnects.
	InvalidateServerAuth(name string, auth *MCPServerAuth) error
}

// PendingAuthRegistration describes a remote MCP server that responded with
// HTTP 401 during initialisation: muster knows where it is and how to
// authenticate against it, but no tools can be exposed until the user
// authenticates.
type PendingAuthRegistration struct {
	// Name is the unique identifier for the server within the aggregator.
	Name string

	// Namespace is the Kubernetes namespace of the MCPServer resource. It is
	// the default namespace for the server's Secret references and the
	// namespace its events are filed under. Empty in filesystem mode.
	Namespace string

	// UID is the Kubernetes UID of the MCPServer resource (MCPServer.UID).
	// Empty in filesystem mode.
	UID string

	// CreatedAt is the creation time of the MCPServer resource
	// (MCPServer.CreatedAt). Zero in filesystem mode.
	CreatedAt time.Time

	// URL is the remote server endpoint.
	URL string

	// ToolPrefix is the per-server tool prefix used when Family is empty.
	ToolPrefix string

	// Family declares that this server is an instance of a family of
	// equivalent servers. When set, tools are exposed as
	// {musterPrefix}_{family.name}_{toolName} with a required parameter
	// named by family.instanceArg.
	Family *MCPServerFamily

	// AuthInfo carries the OAuth metadata returned in the 401 response.
	AuthInfo *AuthInfo

	// AuthConfig describes how to forward or exchange tokens, when set.
	AuthConfig *MCPServerAuth

	// RequestMeta carries MCPServer.RequestMeta to the session-scoped clients.
	// A pending-auth server serves its tool calls from a per-session client the
	// aggregator builds, not from the one the client factory built, so the
	// entries have to travel with the registration or spec.requestMeta would
	// stop applying the moment a server needs a login.
	RequestMeta map[string]string

	// Timeout is the server's spec.timeout, the budget every operation on a
	// per-session client runs under; zero means the client's default. It
	// travels with the registration for the same reason RequestMeta does.
	Timeout time.Duration

	// MaxCallDuration is the server's spec.progress.maxDuration, how long progress
	// may keep a tool call on a per-session client going. It travels with the
	// registration for the same reason Timeout does.
	MaxCallDuration time.Duration

	// Headers carries MCPServer.Headers to the per-session clients: the HTTP
	// headers the definition sends with every request to the server (a
	// toolset selector, for one). They travel with the registration for the
	// same reason RequestMeta does. A session's Authorization header is its own
	// credential, never an entry of the definition.
	Headers map[string]string

	// HeadersFrom carries MCPServer.HeadersFrom, the references of headers
	// whose values a per-session client reads from a Secret when it connects.
	// The values never travel with the registration.
	HeadersFrom []MCPServerHeaderFrom
}

// CallTool implements the ToolCaller interface by delegating to the aggregator handler.
// It provides a standardized way to execute tools with proper error handling
// and result formatting. The method converts the aggregator's result format to the format
// expected by the workflow system.
func (atc *ToolCaller) CallTool(ctx context.Context, toolName string, args map[string]interface{}) (map[string]interface{}, error) {
	aggregatorHandler := GetAggregator()
	if aggregatorHandler == nil {
		return nil, fmt.Errorf("aggregator handler not available")
	}

	// Check if tool is available before calling
	if !aggregatorHandler.IsToolAvailable(toolName) {
		return nil, fmt.Errorf("tool %s is not available", toolName)
	}

	// Argument values are caller data and can carry credentials: log names only.
	logging.Debug("APIToolCaller", "Calling tool %s with args: %s", toolName, logging.KeyNames(args))

	// Call the tool through the aggregator handler
	result, err := aggregatorHandler.CallTool(ctx, toolName, args)
	if err != nil {
		logging.Error("APIToolCaller", err, "Failed to call tool %s", toolName)
		return nil, fmt.Errorf("failed to call tool %s: %w", toolName, err)
	}

	if result == nil {
		return nil, fmt.Errorf("tool %s returned nil result", toolName)
	}

	// Convert CallToolResult to map format
	responseData := make(map[string]interface{})

	// Handle different types of content
	for i, content := range result.Content {
		if text, ok := content.(string); ok {
			if i == 0 {
				responseData["text"] = text
			} else {
				responseData[fmt.Sprintf("text_%d", i)] = text
			}
		} else {
			// Handle other content types as generic data
			if i == 0 {
				responseData["content"] = content
			} else {
				responseData[fmt.Sprintf("content_%d", i)] = content
			}
		}
	}

	// Add success indicator
	responseData["success"] = !result.IsError

	logging.Debug("APIToolCaller", "Tool %s call completed successfully", toolName)
	return responseData, nil
}

// CallToolInternal implements the workflow ToolCaller interface by delegating to the aggregator handler.
// This method provides direct access to the raw MCP tool result format, which is used by
// workflow execution and other internal subsystems that need unmodified tool results.
func (atc *ToolCaller) CallToolInternal(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	aggregatorHandler := GetAggregator()
	if aggregatorHandler == nil {
		return nil, fmt.Errorf("aggregator handler not available")
	}

	// Check if tool is available before calling
	if !aggregatorHandler.IsToolAvailable(toolName) {
		return nil, fmt.Errorf("tool %s is not available", toolName)
	}

	logging.Debug("APIToolCaller", "Calling tool %s internally with args: %s", toolName, logging.KeyNames(args))

	// Delegate directly to the aggregator handler
	result, err := aggregatorHandler.CallToolInternal(WithExactMCPServerKeys(ctx), toolName, args)
	if err != nil {
		logging.Error("APIToolCaller", err, "Failed to call tool %s internally", toolName)
		return nil, fmt.Errorf("failed to call tool %s: %w", toolName, err)
	}

	logging.Debug("APIToolCaller", "Tool %s internal call completed successfully", toolName)
	return result, nil
}

// ToolChecker implements config.ToolAvailabilityChecker using the API layer.
// It provides a way for the configuration system to validate tool availability
// without direct coupling to the aggregator implementation.
type ToolChecker struct{}

// NewToolChecker creates a new API-based tool checker instance.
// The returned ToolChecker uses the API service locator pattern to access
// aggregator functionality for tool availability checking.
//
// Returns:
//   - *ToolChecker: A new tool checker instance
func NewToolChecker() *ToolChecker {
	return &ToolChecker{}
}

// IsToolAvailable checks if a tool is available using the aggregator API handler.
// This method provides the config package with a way to validate tool availability
// during configuration loading and validation without creating tight coupling.
func (atc *ToolChecker) IsToolAvailable(toolName string) bool {
	aggregatorHandler := GetAggregator()
	if aggregatorHandler == nil {
		return false
	}
	return aggregatorHandler.IsToolAvailable(toolName)
}

// MissingToolsForSession returns the subset of toolNames that is unavailable
// for the calling session, using the aggregator API handler. This lets
// consumers validate availability of SSO family tools without depending on a
// prior list_tools call in the session. When the aggregator is unavailable, all
// requested tools are reported missing.
func (atc *ToolChecker) MissingToolsForSession(ctx context.Context, toolNames []string) []string {
	aggregatorHandler := GetAggregator()
	if aggregatorHandler == nil {
		return toolNames
	}
	return aggregatorHandler.MissingToolsForSession(ctx, toolNames)
}

// GetAvailableTools returns all available tools using the aggregator API handler.
// This method enables the config package to perform comprehensive tool availability
// checks and provide detailed validation feedback.
func (atc *ToolChecker) GetAvailableTools() []string {
	aggregatorHandler := GetAggregator()
	if aggregatorHandler == nil {
		return []string{}
	}
	return aggregatorHandler.GetAvailableTools()
}
