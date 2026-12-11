package aggregator

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/metatools"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
)

// registryStamp is a digest of every registry input of a session's tool
// assembly over the servers a caller sees: which of them are registered,
// each one's service state and count of state changes, its client, the time
// its backend was last seen to change, its tool list's version, its entry's
// serial (a registration under the same name is another entry), its prefix
// and its family, and which families fall back to per-server names (a
// server the caller does not see can make its family fall back). Two
// assemblies over the same session view, the same visibility and the same
// stamp produce the same tools.
type registryStamp [sha256.Size]byte

// routingPass is what one assembly writes to the registry's routing tables:
// the exposed tool names it handed out (nameMapping), the family names it
// withdrew, and the family providers it upserted and pruned
// (syncFamilyIndex). The tables are shared by every session -- a call
// resolves through them -- so a listing served from the session catalogue
// cache applies its pass again, leaving them exactly as a fresh assembly
// would.
type routingPass struct {
	names       []routingName
	removed     []string
	contributed map[string]map[string]struct{}
	emissions   []familyEmission
}

// routingName is one exposed tool name an assembly handed out.
type routingName struct {
	exposed  string
	resolved resolvedName
}

// exposeTool returns the exposed name of a server's tool and records it for
// applyRouting. Caller must not hold r.nameMu.
func (p *routingPass) exposeTool(r *ServerRegistry, serverName, toolName string) string {
	exposed := r.PreviewExposedToolName(serverName, toolName)
	p.names = append(p.names, routingName{
		exposed:  exposed,
		resolved: resolvedName{serverName: serverName, originalName: toolName, itemType: metatools.ItemKindTool},
	})
	return exposed
}

// applyRouting writes an assembly's pass to the routing tables. Caller must
// not hold r.nameMu.
func (r *ServerRegistry) applyRouting(pass *routingPass) {
	r.nameMu.Lock()
	for _, n := range pass.names {
		r.nameMapping[n.exposed] = n.resolved
	}
	for _, exposed := range pass.removed {
		delete(r.familyMappings, exposed)
	}
	r.nameMu.Unlock()
	r.syncFamilyIndex(pass.contributed, pass.emissions)
}

// catalogueStampLocked returns the registry's stamp now over the servers
// sees admits, every server when sees is nil. Caller must hold r.mu (read or
// write) and not r.nameMu.
func (r *ServerRegistry) catalogueStampLocked(sees func(string) bool) registryStamp {
	h := sha256.New()
	var buf [8]byte
	putUint := func(v uint64) {
		binary.BigEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	putString := func(v string) {
		putUint(uint64(len(v)))
		h.Write([]byte(v))
	}

	names := make([]string, 0, len(r.servers))
	for name := range r.servers {
		if sees == nil || sees(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	r.nameMu.RLock()
	fallback := slices.Sorted(maps.Keys(r.familyFallbackStatusLocked()))
	prefixes := make([]string, len(names))
	families := make([]api.MCPServerFamily, len(names))
	for i, name := range names {
		prefixes[i] = r.serverPrefixes[name]
		if f := r.serverFamilies[name]; f != nil {
			families[i] = *f
		}
	}
	r.nameMu.RUnlock()
	putUint(uint64(len(fallback)))
	for _, family := range fallback {
		putString(family)
	}

	for i, name := range names {
		info := r.servers[name]
		status, stateVersion, versioned := serviceStateOf(name)
		info.mu.RLock()
		hasClient := info.Client != nil
		rolledAt, toolsVersion := info.rolledAt, info.toolsVersion
		info.mu.RUnlock()

		putString(name)
		putString(prefixes[i])
		putString(families[i].Name)
		putString(families[i].InstanceArg)
		putString(string(status))
		if versioned {
			putUint(1)
			putUint(stateVersion)
		} else {
			putUint(0)
		}
		if hasClient {
			putUint(1)
		} else {
			putUint(0)
		}
		putUint(uint64(rolledAt.UnixNano()))
		putUint(toolsVersion)
		putUint(info.serial)
	}
	var stamp registryStamp
	h.Sum(stamp[:0])
	return stamp
}

// serviceStateOf returns the server's service state and, when its service
// counts them, the number of its state changes: a server that went down and
// came back between two stamps has another count, though the same state.
func serviceStateOf(name string) (state api.ServiceState, version uint64, versioned bool) {
	services := api.GetServiceRegistry()
	if services == nil {
		return api.StateUnknown, 0, false
	}
	svc, ok := services.Get(name)
	if !ok {
		return api.StateUnknown, 0, false
	}
	if v, ok := svc.(api.StateVersioned); ok {
		version, versioned = v.StateVersion()
	}
	return svc.GetState(), version, versioned
}

// CatalogueStamp returns the registry's stamp now over the servers sees
// admits, every server when sees is nil.
func (r *ServerRegistry) CatalogueStamp(sees func(string) bool) registryStamp {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.catalogueStampLocked(sees)
}

// sessionAssembly is one assembly of a session's server tools, with what the
// session catalogue cache needs to serve it again.
type sessionAssembly struct {
	tools []mcp.Tool
	pass  *routingPass
	// stamp is the registry's stamp when the assembly read the registry.
	stamp registryStamp
	// current is false when the view held an entry listed before its
	// server's backend changed (a re-listing the request did not wait for):
	// such an assembly is served once and never cached.
	current bool
}

// AssembleSessionTools is ToolsForSessionViewOf for the session catalogue
// cache: it applies the assembly's routing writes as ToolsForSessionViewOf
// does and returns them, the registry's stamp taken under the same lock, and
// whether every entry of caps was current.
func (r *ServerRegistry) AssembleSessionTools(caps map[string]*oauthstore.Capabilities, sees func(serverName string) bool) sessionAssembly {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := sessionAssembly{stamp: r.catalogueStampLocked(sees), current: true}
	for serverName, c := range caps {
		if sees != nil && !sees(serverName) {
			continue
		}
		info, ok := r.servers[serverName]
		if ok && c != nil && info.RequiresSessionAuth() && !info.IsDown() && info.PredatesRoll(c.ListedAt) {
			out.current = false
		}
	}
	var contributions []serverToolContribution
	for serverName, info := range r.servers {
		if sees != nil && !sees(serverName) {
			continue
		}
		if c, ok := r.sessionToolContribution(caps, serverName, info); ok {
			contributions = append(contributions, c)
		}
	}
	out.tools, out.pass = r.assembleExposedToolsPass(contributions)
	r.applyRouting(out.pass)
	return out
}

// ReplayIfStamped applies pass again when the registry's stamp over the
// servers sees admits is still stamp, under the registry lock so no registry
// change lands between the check and the writes, and reports whether it did.
func (r *ServerRegistry) ReplayIfStamped(stamp registryStamp, pass *routingPass, sees func(string) bool) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.catalogueStampLocked(sees) != stamp {
		return false
	}
	r.applyRouting(pass)
	return true
}

// visibilityKey is the part of the caller's visibility that decides which
// servers' tools it is listed.
func visibilityKey(view api.ServerVisibility) string {
	return view.CacheKey()
}
