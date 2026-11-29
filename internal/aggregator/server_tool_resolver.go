package aggregator

import (
	"strings"

	"github.com/giantswarm/muster/v5/internal/api"
)

// ResolveServerTool implements api.ServerToolResolver: it finds a tool of a
// server in muster's own namespace by the server's name and the tool's own
// name, among the tools muster lists for itself.
//
// A server of another namespace (registry key "<namespace>/<name>") is not
// resolved: calls made as muster reach only muster's own servers. Neither is
// a server that requires a session's sign-in, since muster lists no tools of
// its own for it. The exposed name is the server's per-server name, which
// routes to that server even when its family groups the tools under a
// shared name.
func (a *AggregatorServer) ResolveServerTool(server, tool string) (api.ServerTool, bool) {
	if server == "muster" && tool == "list_runs" {
		if api.GetProcedureRunTools() == nil {
			return api.ServerTool{}, false
		}
		return api.ServerTool{Exposed: "core_" + api.ProcedureRunList, ReadOnly: true}, true
	}
	if server == "" || tool == "" || strings.Contains(server, "/") {
		return api.ServerTool{}, false
	}
	info, ok := a.registry.GetServerInfo(server)
	if !ok {
		return api.ServerTool{}, false
	}
	info.mu.RLock()
	var (
		found    bool
		readOnly bool
	)
	for _, t := range info.Tools {
		if t.Name == tool {
			found = true
			readOnly = t.Annotations.ReadOnlyHint != nil && *t.Annotations.ReadOnlyHint
			break
		}
	}
	info.mu.RUnlock()
	if !found {
		return api.ServerTool{}, false
	}
	return api.ServerTool{Exposed: a.registry.ExposedToolName(server, tool), ReadOnly: readOnly}, true
}

var _ api.ServerToolResolver = (*AggregatorServer)(nil)
