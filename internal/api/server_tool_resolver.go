package api

import "sync"

// ServerTool is a downstream server's tool as the aggregator exposes it.
type ServerTool struct {
	// Exposed is the name muster exposes the tool under, the name
	// AggregatorHandler.CallToolInternal takes.
	Exposed string
	// ReadOnly is the tool's readOnlyHint annotation: true only when the
	// server declares that the tool does not modify its environment.
	ReadOnly bool
	// SessionAuth is true when the server requires per-session
	// authentication (such as a person's sign-in), so muster lists no
	// shared tools for it. ResolveServerTool returns ok=false alongside
	// SessionAuth=true and Exposed set to the server's exposed tool name,
	// so an organization principal's call can reach CallToolInternal and
	// receive the permanent needs-person refusal.
	SessionAuth bool
}

// ServerToolResolver finds a tool by its namespace, server name and tool name,
// as a definition names it (<MCPServer>.<tool>), for callers that act outside
// a user session: the durable-run controller.
type ServerToolResolver interface {
	// ResolveServerTool returns the server's tool in namespace, and whether
	// muster currently serves it. An empty namespace names muster's own
	// namespace.
	ResolveServerTool(namespace, server, tool string) (ServerTool, bool)
}

var (
	serverToolResolver      ServerToolResolver
	serverToolResolverMutex sync.RWMutex
)

// RegisterServerToolResolver registers the server tool resolver; nil
// unregisters it.
func RegisterServerToolResolver(r ServerToolResolver) {
	serverToolResolverMutex.Lock()
	defer serverToolResolverMutex.Unlock()
	serverToolResolver = r
}

// GetServerToolResolver returns the registered resolver, or nil when no
// aggregator runs.
func GetServerToolResolver() ServerToolResolver {
	serverToolResolverMutex.RLock()
	defer serverToolResolverMutex.RUnlock()
	return serverToolResolver
}
