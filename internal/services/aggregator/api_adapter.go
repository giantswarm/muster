package aggregator

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/aggregator"
	"github.com/giantswarm/muster/v5/internal/api"

	"github.com/mark3labs/mcp-go/mcp"
)

// APIAdapter adapts the AggregatorService to implement api.AggregatorHandler
type APIAdapter struct {
	service *AggregatorService
}

// NewAPIAdapter creates a new aggregator API adapter
func NewAPIAdapter(s *AggregatorService) *APIAdapter {
	return &APIAdapter{service: s}
}

// GetServiceData returns aggregator service data
func (a *APIAdapter) GetServiceData() map[string]interface{} {
	if a.service == nil {
		return nil
	}
	return a.service.GetServiceData()
}

// GetEndpoint returns the aggregator's SSE endpoint URL
func (a *APIAdapter) GetEndpoint() string {
	if a.service == nil {
		return ""
	}
	return a.service.GetEndpoint()
}

// GetPort returns the aggregator port
func (a *APIAdapter) GetPort() int {
	if a.service == nil {
		return 0
	}
	// Extract port from service data
	data := a.service.GetServiceData()
	if port, ok := data["port"].(int); ok {
		return port
	}
	return 0
}

// CallTool calls a tool and returns the result in API format
func (a *APIAdapter) CallTool(ctx context.Context, toolName string, args map[string]interface{}) (*api.CallToolResult, error) {
	if a.service == nil {
		return nil, fmt.Errorf("aggregator service not available")
	}

	manager := a.service.GetManager()
	if manager == nil {
		return nil, fmt.Errorf("aggregator manager not available")
	}

	server := manager.GetAggregatorServer()
	if server == nil {
		return nil, fmt.Errorf("aggregator server not available")
	}

	// Call the tool through the aggregator server
	result, err := server.CallToolInternal(ctx, toolName, args)
	if err != nil {
		return nil, err
	}

	// Convert MCP result to API result
	content := make([]interface{}, len(result.Content))
	for i, c := range result.Content {
		if textContent, ok := c.(mcp.TextContent); ok {
			content[i] = textContent.Text
		} else {
			content[i] = c
		}
	}

	return &api.CallToolResult{
		Content: content,
		IsError: result.IsError,
	}, nil
}

// CallToolInternal calls a tool and returns the raw MCP result
func (a *APIAdapter) CallToolInternal(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	if a.service == nil {
		return nil, fmt.Errorf("aggregator service not available")
	}

	manager := a.service.GetManager()
	if manager == nil {
		return nil, fmt.Errorf("aggregator manager not available")
	}

	server := manager.GetAggregatorServer()
	if server == nil {
		return nil, fmt.Errorf("aggregator server not available")
	}

	// Delegate directly to the aggregator server
	return server.CallToolInternal(ctx, toolName, args)
}

// IsToolAvailable checks if a tool is available
func (a *APIAdapter) IsToolAvailable(toolName string) bool {
	if a.service == nil {
		return false
	}

	manager := a.service.GetManager()
	if manager == nil {
		return false
	}

	server := manager.GetAggregatorServer()
	if server == nil {
		return false
	}

	return server.IsToolAvailable(toolName)
}

// MissingToolsForSession returns the subset of toolNames that is unavailable
// for the calling session, resolving SSO family tools against the session's
// accessible tool set (CapabilityStore) so availability is not order-dependent
// on a prior list_tools call. When the aggregator is unavailable, all requested
// tools are reported missing.
func (a *APIAdapter) MissingToolsForSession(ctx context.Context, toolNames []string) []string {
	if a.service == nil {
		return toolNames
	}

	manager := a.service.GetManager()
	if manager == nil {
		return toolNames
	}

	server := manager.GetAggregatorServer()
	if server == nil {
		return toolNames
	}

	return server.MissingToolsForSession(ctx, toolNames)
}

// GetAvailableTools returns all available tools
func (a *APIAdapter) GetAvailableTools() []string {
	if a.service == nil {
		return []string{}
	}

	manager := a.service.GetManager()
	if manager == nil {
		return []string{}
	}

	server := manager.GetAggregatorServer()
	if server == nil {
		return []string{}
	}

	return server.GetAvailableTools()
}

// ServerHasTools reports whether the server registered under name lists at
// least one tool.
func (a *APIAdapter) ServerHasTools(name string) bool {
	if a.service == nil {
		return false
	}

	manager := a.service.GetManager()
	if manager == nil {
		return false
	}

	server := manager.GetAggregatorServer()
	if server == nil {
		return false
	}

	return server.ServerHasTools(name)
}

// UpdateCapabilities updates the aggregator's capabilities
func (a *APIAdapter) UpdateCapabilities() {
	if a.service == nil {
		return
	}

	manager := a.service.GetManager()
	if manager == nil {
		return
	}

	server := manager.GetAggregatorServer()
	if server == nil {
		return
	}

	server.UpdateCapabilities()
}

// RegisterServerPendingAuth registers a server that requires OAuth authentication.
func (a *APIAdapter) RegisterServerPendingAuth(registration api.PendingAuthRegistration) error {
	if a.service == nil {
		return fmt.Errorf("aggregator service not available")
	}

	manager := a.service.GetManager()
	if manager == nil {
		return fmt.Errorf("aggregator manager not available")
	}

	var aggregatorAuthInfo *aggregator.AuthInfo
	if registration.AuthInfo != nil {
		aggregatorAuthInfo = &aggregator.AuthInfo{
			Issuer:              registration.AuthInfo.Issuer,
			Scope:               registration.AuthInfo.Scope,
			ResourceMetadataURL: registration.AuthInfo.ResourceMetadataURL,
			Resource:            registration.AuthInfo.Resource,
		}
	}

	return manager.RegisterServerPendingAuth(aggregator.PendingAuthRegistration{
		ServerRegistration: aggregator.ServerRegistration{
			Name:            registration.Name,
			Namespace:       registration.Namespace,
			UID:             registration.UID,
			CreatedAt:       registration.CreatedAt,
			ToolPrefix:      registration.ToolPrefix,
			Family:          registration.Family,
			Timeout:         registration.Timeout,
			MaxCallDuration: registration.MaxCallDuration,
		},
		URL:         registration.URL,
		AuthInfo:    aggregatorAuthInfo,
		AuthConfig:  registration.AuthConfig,
		RequestMeta: registration.RequestMeta,
		Headers:     registration.Headers,
		HeadersFrom: registration.HeadersFrom,
	})
}

// DeregisterServer removes a server from the aggregator.
func (a *APIAdapter) DeregisterServer(name string) error {
	if a.service == nil {
		return fmt.Errorf("aggregator service not available")
	}

	manager := a.service.GetManager()
	if manager == nil {
		return fmt.Errorf("aggregator manager not available")
	}

	server := manager.GetAggregatorServer()
	if server == nil {
		return fmt.Errorf("aggregator server not available")
	}

	return server.DeregisterServer(name)
}

// InvalidateServerAuth retires the registration if its auth settings changed.
func (a *APIAdapter) InvalidateServerAuth(name string, auth *api.MCPServerAuth) error {
	if a.service == nil || a.service.GetManager() == nil {
		return nil
	}
	return a.service.GetManager().InvalidateServerAuth(name, auth)
}

// Register registers this adapter with the API package
func (a *APIAdapter) Register() {
	api.RegisterAggregator(a)
	api.RegisterServerToolResolver(a)
	api.RegisterMCPEventPoller(a)
	api.RegisterIDJAGResolver(a)
}

// ResolveIDJAG implements api.IDJAGResolver.
func (a *APIAdapter) ResolveIDJAG(ctx context.Context, serverKey, serverURL string, grant *api.IDJAGConfig) (*api.IDJAGConfig, error) {
	return aggregator.ResolveIDJAG(ctx, serverKey, serverURL, grant)
}

// PollMCPEvents implements api.MCPEventPoller: an events/poll answered as
// muster answers its clients', as the caller of ctx.
func (a *APIAdapter) PollMCPEvents(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	if a.service == nil || a.service.GetManager() == nil || a.service.GetManager().GetAggregatorServer() == nil {
		return nil, fmt.Errorf("aggregator server is unavailable")
	}
	return a.service.GetManager().GetAggregatorServer().PollMCPEvents(ctx, req)
}

// ResolveServerTool implements api.ServerToolResolver.
func (a *APIAdapter) ResolveServerTool(namespace, server, tool string) (api.ServerTool, bool) {
	if a.service == nil {
		return api.ServerTool{}, false
	}
	manager := a.service.GetManager()
	if manager == nil {
		return api.ServerTool{}, false
	}
	aggregatorServer := manager.GetAggregatorServer()
	if aggregatorServer == nil {
		return api.ServerTool{}, false
	}
	return aggregatorServer.ResolveServerTool(namespace, server, tool)
}

// ResolvePrincipalServerTool implements api.PrincipalServerToolResolver.
func (a *APIAdapter) ResolvePrincipalServerTool(ctx context.Context, server, tool string) (api.ServerTool, bool) {
	if a.service == nil || a.service.GetManager() == nil {
		return api.ServerTool{}, false
	}
	aggregatorServer := a.service.GetManager().GetAggregatorServer()
	if aggregatorServer == nil {
		return api.ServerTool{}, false
	}
	return aggregatorServer.ResolvePrincipalServerTool(ctx, server, tool)
}

var (
	_ api.ServerToolResolver          = (*APIAdapter)(nil)
	_ api.PrincipalServerToolResolver = (*APIAdapter)(nil)
)

// AuthorizationServerConflict implements api.AuthorizationServerConflictChecker.
func (a *APIAdapter) AuthorizationServerConflict(serverName string) error {
	if a.service == nil {
		return nil
	}
	manager := a.service.GetManager()
	if manager == nil {
		return nil
	}
	server := manager.GetAggregatorServer()
	if server == nil {
		return nil
	}
	return server.AuthorizationServerConflict(serverName)
}

// DescriptionConflict implements api.AuthorizationServerDescriptionChecker.
func (a *APIAdapter) DescriptionConflict(key string, previous, auth *api.MCPServerAuth, newClient bool) error {
	if a.service == nil {
		return nil
	}
	manager := a.service.GetManager()
	if manager == nil {
		return nil
	}
	server := manager.GetAggregatorServer()
	if server == nil {
		return nil
	}
	return server.DescriptionConflict(key, previous, auth, newClient)
}

// ServerTools implements api.ServerToolLister.
func (a *APIAdapter) ServerTools(ctx context.Context, server string) ([]mcp.Tool, bool) {
	if a.service == nil || a.service.GetManager() == nil || a.service.GetManager().GetAggregatorServer() == nil {
		return nil, false
	}
	return a.service.GetManager().GetAggregatorServer().ServerTools(ctx, server)
}

// PollEvents dispatches the events extension on the organization's connection.
func (a *APIAdapter) PollEvents(ctx context.Context, server, name string, args map[string]any, cursor string) (map[string]any, error) {
	if a.service == nil || a.service.GetManager() == nil {
		return nil, fmt.Errorf("aggregator is unavailable")
	}
	s := a.service.GetManager().GetAggregatorServer()
	if s == nil {
		return nil, fmt.Errorf("aggregator server is unavailable")
	}
	return s.PollEvents(ctx, server, name, args, cursor)
}
