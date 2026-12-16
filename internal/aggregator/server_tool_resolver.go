package aggregator

import (
	"context"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/pkg/logging"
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
	key, ok := a.definitionServerKey(namespace, server, tool)
	if !ok {
		return api.ServerTool{}, false
	}
	info, ok := a.registry.GetServerInfo(key)
	if !ok {
		return api.ServerTool{}, false
	}
	if info.RequiresSessionAuth() {
		return api.ServerTool{Exposed: a.registry.PreviewExposedToolName(key, tool), SessionAuth: true}, false
	}
	info.mu.RLock()
	listed, found := toolNamed(info.Tools, tool)
	resolved := serverToolOf("", listed)
	info.mu.RUnlock()
	if !found {
		return api.ServerTool{}, false
	}
	exposed, recorded := a.registry.ExposedToolNameOf(key, info, tool)
	if !recorded {
		// The server was removed or replaced since it was read.
		return api.ServerTool{}, false
	}
	resolved.Exposed = exposed
	return resolved, true
}

// ResolvePrincipalServerTool implements api.PrincipalServerToolResolver: it
// finds a tool of a server that serves the organization principal of ctx
// (spec.auth.principalAudience) among the tools the server lists to that
// principal's own session, the catalogue its calls are routed by. The
// principal's session holds that catalogue per server in the capability
// store, which follows a live connection: a re-registration drops it, a
// redeploy or list_changed re-lists it, and the capability poll keeps it
// current. So the tool is resolved only while this replica holds the
// session's connection to the server: one is opened first when there is
// none, as a listing of the principal's tools opens it, and a server whose
// connect failed is left to its backoff and resolves nothing meanwhile. An
// entry kept without a connection (the pool emptied by a restart or an idle
// hour) is never read: the server may have changed since it was listed.
// Exposed is the name ResolveServerTool previews for the server's tools.
func (a *AggregatorServer) ResolvePrincipalServerTool(ctx context.Context, server, tool string) (api.ServerTool, bool) {
	p, ok := api.OrganizationPrincipalFromContext(ctx)
	if !ok || a.capabilityStore == nil {
		return api.ServerTool{}, false
	}
	key, ok := a.definitionServerKey(p.Namespace, server, tool)
	if !ok {
		return api.ServerTool{}, false
	}
	info, ok := a.registry.GetServerInfo(key)
	if !ok || !ShouldUsePrincipalToken(info) || principalServerRefusal(p, info) != nil {
		return api.ServerTool{}, false
	}
	caps := a.principalCatalogue(ctx, p, key, info)
	if caps == nil {
		return api.ServerTool{}, false
	}
	listed, found := toolNamed(caps.Tools, tool)
	if !found {
		return api.ServerTool{}, false
	}
	resolved := serverToolOf(a.registry.PreviewExposedToolName(key, tool), listed)
	resolved.SessionAuth = true
	return resolved, true
}

// principalCatalogue returns what the server key offers the session of the
// principal p through the session's connection to it, opening the
// connection when this replica holds none (connectPrincipalServer) and
// re-listing an entry that predates a change seen on the server
// (freshenSessionView). nil without a connection or an entry.
func (a *AggregatorServer) principalCatalogue(ctx context.Context, p api.OrganizationPrincipal, key string, info *ServerInfo) *oauthstore.Capabilities {
	if a.connPool == nil {
		return nil
	}
	sessionID := p.SessionID()
	a.connectPrincipalServer(ctx, p, key, info)
	if _, pooled := a.connPool.Get(sessionID, key); !pooled {
		return nil
	}
	cached, err := a.capabilityStore.Get(ctx, sessionID, key)
	if err != nil {
		logging.Warn("Aggregator", "Could not read what %s offers %s: %v", key, p.Subject(), err)
		return nil
	}
	if cached == nil {
		return nil
	}
	view := map[string]*oauthstore.Capabilities{key: cached}
	a.freshenSessionView(ctx, sessionID, view, readyWait{})
	return view[key]
}

// definitionServerKey is the registry key of server, as a definition in
// namespace names it, and false when the reference names none: an empty
// server or tool, or a server of another namespace ("/").
func (a *AggregatorServer) definitionServerKey(namespace, server, tool string) (string, bool) {
	if server == "" || tool == "" || strings.Contains(server, "/") {
		return "", false
	}
	musterNS := a.config.MusterNamespace
	if musterNS == "" {
		musterNS = "default"
	}
	return api.MCPServerKey(namespace, server, musterNS), true
}

// toolNamed returns the tool of tools named name.
func toolNamed(tools []mcp.Tool, name string) (mcp.Tool, bool) {
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return mcp.Tool{}, false
}

// serverToolOf is listed, exposed as exposed, with its readOnlyHint,
// destructiveHint and idempotentHint annotations copied.
func serverToolOf(exposed string, listed mcp.Tool) api.ServerTool {
	annotations := listed.Annotations
	return api.ServerTool{
		Exposed:         exposed,
		ReadOnly:        annotations.ReadOnlyHint != nil && *annotations.ReadOnlyHint,
		DestructiveHint: copyBool(annotations.DestructiveHint),
		IdempotentHint:  copyBool(annotations.IdempotentHint),
	}
}

func copyBool(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

var (
	_ api.ServerToolResolver          = (*AggregatorServer)(nil)
	_ api.PrincipalServerToolResolver = (*AggregatorServer)(nil)
)
