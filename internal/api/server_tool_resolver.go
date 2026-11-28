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
}

// ServerToolResolver finds a tool by its server's name and its own, as a
// definition names it (<MCPServer>.<tool>), for callers that act as muster
// itself rather than for a session: the durable-run controller.
type ServerToolResolver interface {
	// ResolveServerTool returns the server's tool, and whether muster
	// currently serves it.
	ResolveServerTool(server, tool string) (ServerTool, bool)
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
