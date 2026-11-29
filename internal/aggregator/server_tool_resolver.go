package aggregator

import (
	"strings"

	"github.com/giantswarm/muster/v5/internal/api"
)

// ResolveServerTool implements api.ServerToolResolver: it finds a tool of a
// server in namespace (or muster's own namespace when namespace is empty) by
// the server's name and the tool's own name, among the tools muster lists for
// that server.
//
// A server name carrying a "/" is not resolved: a definition names only
// servers of its own namespace, never another namespace's. A server that
// requires per-session authentication lists no shared tools, so ok is false,
// with SessionAuth set and Exposed carrying its exposed name so an
// organization principal's call can reach CallToolInternal and receive a
// permanent needs-person refusal. The exposed name is the server's per-server
// name, which routes to that server even when its family groups the tools
// under a shared name. muster.list_runs names the core run list tool in every
// namespace.
func (a *AggregatorServer) ResolveServerTool(namespace, server, tool string) (api.ServerTool, bool) {
	if server == "muster" && tool == "list_runs" {
		if api.GetProcedureRunTools() == nil {
			return api.ServerTool{}, false
		}
		return api.ServerTool{Exposed: "core_" + api.ProcedureRunList, ReadOnly: true, Builtin: true}, true
	}
	if server == "" || tool == "" || strings.Contains(server, "/") {
		return api.ServerTool{}, false
	}
	musterNS := a.config.MusterNamespace
	if musterNS == "" {
		musterNS = "default"
	}
	key := api.MCPServerKey(namespace, server, musterNS)
	info, ok := a.registry.GetServerInfo(key)
	if !ok {
		return api.ServerTool{}, false
	}
	if info.RequiresSessionAuth() {
		return api.ServerTool{Exposed: a.registry.PreviewExposedToolName(key, tool), SessionAuth: true}, false
	}
	info.mu.RLock()
	var (
		found           bool
		readOnly        bool
		destructiveHint *bool
		idempotentHint  *bool
	)
	for _, t := range info.Tools {
		if t.Name == tool {
			found = true
			readOnly = t.Annotations.ReadOnlyHint != nil && *t.Annotations.ReadOnlyHint
			if t.Annotations.DestructiveHint != nil {
				v := *t.Annotations.DestructiveHint
				destructiveHint = &v
			}
			if t.Annotations.IdempotentHint != nil {
				v := *t.Annotations.IdempotentHint
				idempotentHint = &v
			}
			break
		}
	}
	info.mu.RUnlock()
	if !found {
		return api.ServerTool{}, false
	}
	return api.ServerTool{
		Exposed:         a.registry.ExposedToolName(key, tool),
		ReadOnly:        readOnly,
		DestructiveHint: destructiveHint,
		IdempotentHint:  idempotentHint,
	}, true
}

var _ api.ServerToolResolver = (*AggregatorServer)(nil)
