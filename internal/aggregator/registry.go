package aggregator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/metatools"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/internal/toolset"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// resolvedName stores the reverse mapping from an exposed (prefixed) name
// back to its origin server and original name.
// resourceServerArg is the argument name callers pass to get_resource to pick
// one of several servers exposing the same resource URI, matching the "server"
// selector the aggregator injects into family-grouped tools.
const resourceServerArg = "server"

type resolvedName struct {
	serverName   string
	originalName string
	itemType     metatools.ItemKind
}

// familyBucket is the per-exposed-name routing record for a family-grouped
// tool. Keeping family + instanceArg alongside the providers lets
// ResolveToolName produce its error message and CallToolInternal strip the
// instance-selector arg without re-deriving the family name from the prefix.
type familyBucket struct {
	family      string
	instanceArg string
	providers   []resolvedName
}

// ServerRegistry manages the collection of registered MCP servers and their capabilities.
//
// The registry maintains a thread-safe mapping of server names to their information,
// including cached capabilities (tools, resources, prompts) and connection status.
// It applies deterministic prefixing ({musterPrefix}_{serverPrefix}_{originalName})
// and maintains a reverse lookup map for routing requests to the correct backend.
//
// Servers that declare spec.family share their exposed name space: every server
// in a family advertises tools as {musterPrefix}_{family}_{toolName} and the
// aggregator injects a required "server" enum parameter so callers select which
// instance handles the call. The "server" parameter is always required when
// family is set, even for single-instance families, so skills written against
// the family name remain stable when instances are added or removed.
//
// Key responsibilities:
//   - Server lifecycle management (registration/deregistration)
//   - Capability caching for performance
//   - Deterministic name prefixing and reverse resolution
//   - Family-based grouping with explicit instance routing
//   - Thread-safe access to server information
//   - Update notifications for capability changes
type ServerRegistry struct {
	servers map[string]*ServerInfo // Map of server name to server information
	mu      sync.RWMutex           // Protects concurrent access to servers map

	// Channel for notifying subscribers about registry changes
	updateChan chan struct{}

	// Reverse lookup: exposed name -> origin server + original name.
	// Populated as a side effect of ExposedToolName/ExposedPromptName/ExposedResourceURI.
	// Protected by nameMu (separate from mu to avoid deadlocks when
	// GetAllTools/GetAllResources/GetAllPrompts call ExposedXxx while holding mu.RLock).
	// serverPrefixes and serverFamilies are also protected by nameMu.
	nameMapping    map[string]resolvedName
	serverPrefixes map[string]string               // server name -> configured prefix
	serverFamilies map[string]*api.MCPServerFamily // server name -> declared family (nil if none)
	nameMu         sync.RWMutex
	musterPrefix   string

	// familyMappings indexes every exposed family tool name back to the family
	// name, required instance arg, and set of providing servers. An entry
	// exists only for tools that are family-grouped; single-server tools fall
	// through to nameMapping. Keys are exposed names (e.g.
	// x_kubernetes_list_pods). Protected by nameMu.
	familyMappings map[string]*familyBucket

	// serials counts the entries stored in servers (ServerInfo.serial).
	// Protected by mu.
	serials uint64

	// resourceMappings indexes every exposed resource URI back to the servers
	// providing it. Unlike tool and prompt names, resource URIs are frequently
	// NOT prefixed -- ExposedResourceURI passes any URI carrying a scheme
	// through unchanged, and in practice every MCP resource URI has one. A
	// single map[string]resolvedName would therefore let two servers exposing
	// the same URI (e.g. two instances of the same backend, both serving
	// "board://schema") silently overwrite each other, routing every read to
	// whichever registered last. Keying by URI with a slice of providers keeps
	// both reachable and lets ResolveResourceName report the ambiguity instead
	// of guessing. Protected by nameMu.
	resourceMappings map[string][]resolvedName
}

// NewServerRegistry creates a new server registry with the specified global prefix.
//
// The registry uses the musterPrefix to ensure all exposed capabilities are
// prefixed appropriately to distinguish them from other MCP tools in the environment.
//
// Args:
//   - musterPrefix: Global prefix applied to all aggregated capabilities (default: "x")
//
// Returns a new, empty server registry ready for use.
func NewServerRegistry(musterPrefix string) *ServerRegistry {
	if musterPrefix == "" {
		musterPrefix = "x"
	}
	return &ServerRegistry{
		servers:        make(map[string]*ServerInfo),
		updateChan:     make(chan struct{}, 1),
		nameMapping:    make(map[string]resolvedName),
		serverPrefixes: make(map[string]string),
		serverFamilies: make(map[string]*api.MCPServerFamily),
		musterPrefix:   musterPrefix,
		familyMappings: make(map[string]*familyBucket),

		resourceMappings: make(map[string][]resolvedName),
	}
}

// ExposedToolName returns the fully prefixed name for a tool and records
// the reverse mapping for later resolution.
//
// Pattern: {musterPrefix}_{serverPrefix}_{originalName}
func (r *ServerRegistry) ExposedToolName(serverName, toolName string) string {
	r.nameMu.Lock()
	defer r.nameMu.Unlock()
	exposed := r.buildExposedNameLocked(serverName, toolName)
	r.nameMapping[exposed] = resolvedName{serverName: serverName, originalName: toolName, itemType: metatools.ItemKindTool}
	return exposed
}

// ExposedToolNameOf is ExposedToolName for the registry entry info, read
// earlier under serverName: the route is recorded only while info is still
// the entry registered under that name, checked under the registry lock that
// a removal holds while it clears routes. A lookup that read the entry before
// the server was removed therefore cannot record a route to it afterwards,
// one that would shadow a replacement registered under the same exposed
// names. recorded is false when the entry is gone or replaced; the name is
// returned either way.
func (r *ServerRegistry) ExposedToolNameOf(serverName string, info *ServerInfo, toolName string) (exposed string, recorded bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if current, ok := r.servers[serverName]; !ok || current != info {
		return r.PreviewExposedToolName(serverName, toolName), false
	}
	return r.ExposedToolName(serverName, toolName), true
}

// PreviewExposedToolName returns the fully prefixed name a tool of serverName
// would carry without mutating the registry's reverse mapping.
func (r *ServerRegistry) PreviewExposedToolName(serverName, toolName string) string {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	return r.buildExposedNameLocked(serverName, toolName)
}

// ExposedPromptName returns the fully prefixed name for a prompt and records
// the reverse mapping for later resolution.
func (r *ServerRegistry) ExposedPromptName(serverName, promptName string) string {
	r.nameMu.Lock()
	defer r.nameMu.Unlock()
	exposed := r.buildExposedNameLocked(serverName, promptName)
	r.nameMapping[exposed] = resolvedName{serverName: serverName, originalName: promptName, itemType: metatools.ItemKindPrompt}
	return exposed
}

// ExposedResourceURI returns the fully prefixed URI for a resource and records
// the reverse mapping for later resolution. URIs with a scheme (e.g. http://)
// are returned unchanged -- prefixing them would produce an invalid scheme
// (RFC 3986 allows only ALPHA / DIGIT / "+" / "-" / "." after the first
// letter, so the underscore-separated tool convention cannot be reused) and
// would break clients that read a resource by the URI they were handed.
//
// Because of that pass-through, distinct servers can legitimately expose the
// same URI. The reverse mapping therefore records every provider rather than
// the most recent one; see resourceMappings.
func (r *ServerRegistry) ExposedResourceURI(serverName, resourceURI string) string {
	r.nameMu.Lock()
	defer r.nameMu.Unlock()

	exposed := resourceURI
	if !strings.Contains(resourceURI, "://") {
		exposed = r.buildExposedNameLocked(serverName, resourceURI)
	}
	r.recordResourceProviderLocked(exposed, serverName, resourceURI)
	return exposed
}

// recordResourceProviderLocked adds serverName to the provider list for an
// exposed resource URI, replacing any existing entry for the same server so
// re-registration (reconnect, capability refresh) stays idempotent.
// Caller must hold nameMu.
func (r *ServerRegistry) recordResourceProviderLocked(exposedURI, serverName, originalURI string) {
	entry := resolvedName{serverName: serverName, originalName: originalURI, itemType: metatools.ItemKindResource}
	providers := r.resourceMappings[exposedURI]
	for i, p := range providers {
		if p.serverName == serverName {
			providers[i] = entry
			return
		}
	}
	r.resourceMappings[exposedURI] = append(providers, entry)
}

// buildExposedNameLocked constructs {musterPrefix}_{serverPrefix}_{name}.
// Caller must hold nameMu.
func (r *ServerRegistry) buildExposedNameLocked(serverName, name string) string {
	prefix := r.serverPrefixes[serverName]
	if prefix == "" {
		prefix = api.MCPServerExposedPrefix(serverName, "")
	}
	if !strings.HasPrefix(name, prefix+"_") {
		name = prefix + "_" + name
	}
	return r.musterPrefix + "_" + name
}

// ToolNames returns the names a server's own tool is exposed under: the
// family-grouped name when the server's family groups its tools, and the
// per-server name. Unlike ExposedToolName it records nothing.
func (r *ServerRegistry) ToolNames(serverName, toolName string) []string {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	names := []string{r.buildExposedNameLocked(serverName, toolName)}
	if family := r.groupedFamilyLocked(serverName, r.familyFallbackStatusLocked()); family != "" {
		names = append([]string{r.familyExposedName(family, toolName)}, names...)
	}
	return names
}

// ExposedToolPrefix returns the prefix every exposed tool of the server
// carries: {musterPrefix}_{family}_ for a member of a family whose tools are
// grouped, else {musterPrefix}_{serverPrefix}_. It needs no tool to have been
// listed, so it names the tools of a server the session has not signed in to
// yet.
func (r *ServerRegistry) ExposedToolPrefix(serverName string) string {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	return r.exposedToolPrefixLocked(serverName, r.familyFallbackStatusLocked())
}

// exposedToolPrefixLocked is ExposedToolPrefix with the family fallback
// status computed by the caller. Caller must hold nameMu.
func (r *ServerRegistry) exposedToolPrefixLocked(serverName string, fallback map[string]bool) string {
	if family := r.groupedFamilyLocked(serverName, fallback); family != "" {
		return r.musterPrefix + "_" + family + "_"
	}
	prefix := r.serverPrefixes[serverName]
	if prefix == "" {
		prefix = api.MCPServerExposedPrefix(serverName, "")
	}
	return r.musterPrefix + "_" + prefix + "_"
}

// GroupedFamily returns the family the server's tools are grouped under, or
// "" for a server outside any family or in a family fallen back to
// per-server prefixing.
func (r *ServerRegistry) GroupedFamily(serverName string) string {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	return r.groupedFamilyLocked(serverName, r.familyFallbackStatusLocked())
}

// groupedFamilyLocked is GroupedFamily. Caller must hold nameMu.
func (r *ServerRegistry) groupedFamilyLocked(serverName string, fallback map[string]bool) string {
	family := r.serverFamilies[serverName]
	if family == nil || family.Name == "" || fallback[family.Name] {
		return ""
	}
	return family.Name
}

// DeclaredOwnerOf returns the server a call to the exposed name would be
// routed to, from the registry's declarations alone, so it also answers for
// a server no session has listed: in a family's name space, the member the
// call's instance argument selects; elsewhere, the server whose tool prefix
// is the longest the name carries (x_git_hub_op belongs to a server prefixed
// git_hub, not to one prefixed git). ok is false when the declarations name
// no single server: a family call without a member's instance argument, or a
// prefix several servers share.
func (r *ServerRegistry) DeclaredOwnerOf(exposedName string, args map[string]any) (owner string, ok bool) {
	r.mu.RLock()
	names := make([]string, 0, len(r.servers))
	for name := range r.servers {
		names = append(names, name)
	}
	r.mu.RUnlock()

	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	if family := r.familyOfExposedNameLocked(exposedName); family != "" {
		for _, name := range names {
			f := r.serverFamilies[name]
			if f == nil || f.Name != family {
				continue
			}
			if selected, _ := args[f.InstanceArg].(string); selected == name {
				return name, true
			}
		}
		return "", false
	}

	fallback := r.familyFallbackStatusLocked()
	var longest string
	shared := false
	for _, name := range names {
		prefix := r.exposedToolPrefixLocked(name, fallback)
		if !strings.HasPrefix(exposedName, prefix) || len(prefix) < len(longest) {
			continue
		}
		if len(prefix) == len(longest) {
			shared = true
			continue
		}
		owner, longest, shared = name, prefix, false
	}
	return owner, owner != "" && !shared
}

// SetServerPrefix configures the prefix to use for a specific server.
// If prefix is empty the server name itself is used. A server outside
// muster's namespace (key "<namespace>/<name>") always carries its namespace
// in front: api.MCPServerExposedPrefix.
func (r *ServerRegistry) SetServerPrefix(serverName, prefix string) {
	r.nameMu.Lock()
	defer r.nameMu.Unlock()
	r.setServerPrefixLocked(serverName, prefix)
}

// setServerPrefixLocked sets the prefix for a server. Caller must hold nameMu.
func (r *ServerRegistry) setServerPrefixLocked(serverName, prefix string) {
	r.serverPrefixes[serverName] = api.MCPServerExposedPrefix(serverName, prefix)
}

// setServerFamilyLocked records the family declared by a server (or removes
// the entry when family is nil). Caller must hold nameMu.
func (r *ServerRegistry) setServerFamilyLocked(serverName string, family *api.MCPServerFamily) {
	if family == nil || family.Name == "" {
		delete(r.serverFamilies, serverName)
		return
	}
	clone := *family
	r.serverFamilies[serverName] = &clone
}

// familyExposedName returns the family-scoped exposed name for a tool:
// {musterPrefix}_{family}_{toolName}. If the original tool name already
// carries the family prefix it is not duplicated.
func (r *ServerRegistry) familyExposedName(family, toolName string) string {
	if !strings.HasPrefix(toolName, family+"_") {
		toolName = family + "_" + toolName
	}
	return r.musterPrefix + "_" + toolName
}

// Register adds a new MCP server to the registry and initializes its capabilities.
//
// This method performs the following operations:
//  1. Validates that the server name is not already in use
//  2. Initializes the MCP client if needed
//  3. Queries the server for its initial capabilities
//  4. Stores the server information and updates the name tracker
//  5. Notifies subscribers of the registry update
//
// The method is thread-safe and can be called concurrently.
//
// Args:
//   - ctx: Context for initialization and capability queries
//   - registration: Server identification (name, toolPrefix, family)
//   - client: MCP client instance for communicating with the server
//
// Returns an error if the server name is already registered, client initialization
// fails, or the server cannot be reached.
func (r *ServerRegistry) Register(ctx context.Context, registration ServerRegistration, client MCPClient) error {
	// Fail fast on duplicate names before touching the client, so a
	// duplicate registration attempt does not re-initialize an
	// already-connected client. The authoritative check happens under the
	// write lock below.
	r.mu.RLock()
	_, exists := r.servers[registration.Name]
	r.mu.RUnlock()
	if exists {
		return fmt.Errorf("server %s already registered", registration.Name)
	}

	// Check if client is already initialized, if not try to initialize
	if initializer, ok := client.(interface{ Initialize(context.Context) error }); ok {
		// Use a short timeout to avoid blocking the registration process
		initCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()

		if err := initializer.Initialize(initCtx); err != nil {
			return fmt.Errorf("failed to initialize client for %s: %w", registration.Name, err)
		}
	}

	info := &ServerInfo{
		Name:            registration.Name,
		Namespace:       registration.Namespace,
		UID:             registration.UID,
		CreatedAt:       registration.CreatedAt,
		Client:          client,
		ToolPrefix:      registration.ToolPrefix,
		Family:          cloneFamily(registration.Family),
		Timeout:         registration.Timeout,
		MaxCallDuration: registration.MaxCallDuration,
		RegisteredAt:    time.Now(),
	}

	// Reserve the registry entry BEFORE fetching capabilities. The capability
	// queries are network calls to the downstream server, and one wedged
	// downstream (e.g. an SSE server that accepts tools/list but never
	// delivers the response event) must not stall every registry reader:
	// the list_tools meta-tool serves from this registry, so holding the
	// write lock across the fetch hangs the whole aggregator (#1113). The
	// reserved entry is visible with an empty capability set until the fetch
	// lands; subscribers are notified once it does. Reserving — rather than
	// inserting after the fetch — keeps the entry deregisterable while the
	// fetch is in flight, so a server that goes unhealthy mid-registration
	// is not left behind as a stale entry blocking re-registration.
	r.mu.Lock()
	if _, exists := r.servers[registration.Name]; exists {
		r.mu.Unlock()
		return fmt.Errorf("server %s already registered", registration.Name)
	}
	r.applyServerRegistrationLocked(registration.Name, registration.ToolPrefix, registration.Family)
	r.serials++
	info.serial = r.serials
	r.servers[registration.Name] = info
	r.mu.Unlock()

	// Fetch initial capabilities from the server, without holding the
	// registry lock and bounded so a wedged downstream cannot pin this
	// goroutine forever either.
	if err := r.fetchInitialCapabilities(ctx, info); err != nil {
		logging.Warn("Aggregator", "Failed to get initial capabilities for %s: %v", registration.Name, err)
		// Log diagnostic information about partial success
		info.mu.RLock()
		logging.Debug("Aggregator", "Server %s registered with %d tools, %d resources, %d prompts",
			registration.Name, len(info.Tools), len(info.Resources), len(info.Prompts))
		info.mu.RUnlock()
	} else {
		info.mu.RLock()
		logging.Info("Aggregator", "Server %s registered successfully with %d tools, %d resources, %d prompts",
			registration.Name, len(info.Tools), len(info.Resources), len(info.Prompts))
		info.mu.RUnlock()
	}

	// The entry may have been deregistered (server went unhealthy) or
	// replaced (pending-auth upsert) while the fetch ran; its client is then
	// already closed or orphaned. Report that instead of pretending the
	// registration held.
	r.mu.Lock()
	if current, exists := r.servers[registration.Name]; !exists || current != info {
		r.mu.Unlock()
		return fmt.Errorf("server %s was deregistered or replaced during registration", registration.Name)
	}
	r.notifyUpdate()
	r.mu.Unlock()

	logging.Info("Aggregator", "Registered MCP server: %s", registration.Name)
	return nil
}

// fetchInitialCapabilities runs the initial capability fetch for a freshly
// reserved registry entry. Each round is bounded by
// registerCapabilityAttemptTimeout and retried up to
// registerCapabilityAttempts times: a retry issues fresh requests, which
// recovers from transports that wedge on an individual request (the SSE
// stream losing a single response event, for instance). Returns the last
// error when every round failed; the caller registers the server with
// whatever was fetched either way.
func (r *ServerRegistry) fetchInitialCapabilities(ctx context.Context, info *ServerInfo) error {
	var lastErr error
	for attempt := range registerCapabilityAttempts {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			return lastErr
		}
		attemptCtx, cancel := context.WithTimeout(ctx, registerCapabilityAttemptTimeout)
		err := r.refreshServerCapabilities(attemptCtx, info)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		logging.Debug("Aggregator", "Capability fetch attempt %d/%d for %s failed: %v",
			attempt+1, registerCapabilityAttempts, info.Name, err)
	}
	return lastErr
}

// Deregister removes an MCP server from the registry and cleans up its resources.
//
// This method safely removes a server from the registry, closes its client connection,
// and notifies subscribers of the change. All tools, resources, and prompts provided
// by the server will no longer be available through the aggregator.
//
// The method is thread-safe and can be called concurrently.
//
// Args:
//   - name: Unique identifier of the server to remove
//
// Returns an error if the server is not found in the registry.
func (r *ServerRegistry) Deregister(name string) error {
	return r.DeregisterRequestedAt(name, time.Now())
}

// DeregisterRequestedAt removes an MCP server like Deregister, but only if the
// registry entry was created before requestedAt. Deregistration can be slow
// (session auth revocation, connection-pool eviction happen first), and a new
// registration for the same name can land in that window — e.g. the
// pending-auth entry created right after a 401 while a stale state=starting
// event is still being processed. Deleting that newer entry would strand the
// server in a state where core_auth_login reports "server not found" until the
// process restarts.
func (r *ServerRegistry) DeregisterRequestedAt(name string, requestedAt time.Time) error {
	_, err := r.deregister(name, requestedAt, false, false)
	return err
}

// RemoveRequestedAt removes an MCP server for good, like DeregisterRequestedAt,
// and also clears the routes of its solo tool and prompt names and of its
// resource URIs. It does so also when the entry is already gone: a
// deregistration on a state change (stopped, failed, reconnecting) removes the
// entry and keeps its routes, so a call still finds the server and is told it
// is not there or waits for it to reconnect. When the server's definition
// goes, the routes must go too: a server that moves to another key (a
// platform namespace) registers under the same exposed names, and the old
// routes would shadow the replacement's tools or make its resources ambiguous.
// An entry registered after requestedAt is kept with its routes.
func (r *ServerRegistry) RemoveRequestedAt(name string, requestedAt time.Time) error {
	_, err := r.deregister(name, requestedAt, false, true)
	return err
}

// DeregisterUnlessSessionAuth removes an MCP server like DeregisterRequestedAt,
// but keeps an entry that requires per-session authentication (a pending-auth
// registration). It exists for deregistrations driven by service state-change
// events: the event handler already declines to act on a server whose registry
// entry says auth_required, but that check and the removal are two steps, and
// the auth-required hook registers the pending-auth entry between them when a
// stale state=starting event is processed just as the server's 401 arrives.
// The RegisteredAt guard does not close that window, because the registration
// can land before the deregistration is timestamped. Deciding under the
// registry lock does. Returns whether an entry was removed.
func (r *ServerRegistry) DeregisterUnlessSessionAuth(name string, requestedAt time.Time) (bool, error) {
	return r.deregister(name, requestedAt, true, false)
}

// deregister removes name's entry. With clearRoutes it also clears the
// server's solo and resource routes, also when the entry is already gone (see
// RemoveRequestedAt). A deregistration that is skipped keeps them.
func (r *ServerRegistry) deregister(name string, requestedAt time.Time, keepSessionAuth, clearRoutes bool) (bool, error) {
	r.mu.Lock()

	info, exists := r.servers[name]
	if !exists {
		if clearRoutes {
			r.nameMu.Lock()
			r.clearRoutesLocked(name)
			r.nameMu.Unlock()
		}
		r.mu.Unlock()
		return false, fmt.Errorf("server %s not found", name)
	}

	if info.RegisteredAt.After(requestedAt) {
		r.mu.Unlock()
		logging.Info("Aggregator", "Skipping deregistration of %s: entry was re-registered after the deregistration was requested", name)
		return false, nil
	}

	if keepSessionAuth && info.RequiresSessionAuth() {
		r.mu.Unlock()
		logging.Info("Aggregator", "Skipping deregistration of %s: entry requires per-session authentication and is kept", name)
		return false, nil
	}

	delete(r.servers, name)

	// Drop family routing state owned by this server so that subsequent calls
	// to a family-grouped tool can no longer be routed to a deregistered
	// instance. (assembleExposedTools withdraws entries of servers that stay
	// registered but stop offering a tool.) Entries that still have
	// surviving providers keep them; entries with no surviving providers are
	// removed entirely. Solo nameMapping and resourceMappings entries stay
	// unless clearRoutes (RemoveRequestedAt): a call that hits them is told
	// the server is not found, or waits for a reconnecting server to return.
	// The listings record routes under r.mu for the servers they find there,
	// so cleared routes are not recorded again for the removed entry.
	r.nameMu.Lock()
	delete(r.serverFamilies, name)
	if clearRoutes {
		r.clearRoutesLocked(name)
	}
	for exposed, bucket := range r.familyMappings {
		filtered := bucket.providers[:0]
		for _, p := range bucket.providers {
			if p.serverName != name {
				filtered = append(filtered, p)
			}
		}
		if len(filtered) == 0 {
			delete(r.familyMappings, exposed)
			continue
		}
		bucket.providers = filtered
	}
	r.nameMu.Unlock()

	r.notifyUpdate()
	r.mu.Unlock()

	// Close the client outside the registry lock: closing a wedged transport
	// can block, and no registry reader should stall behind it (#1113). The
	// entry is already gone from the map, so nothing new can reach the client
	// through the registry. Closing also aborts an in-flight initial
	// capability fetch for this entry, which then notices the eviction and
	// reports the registration as failed.
	if info.Client != nil {
		if err := info.Client.Close(); err != nil {
			logging.Warn("Aggregator", "Error closing client for %s: %v", name, err)
		}
	}

	logging.Info("Aggregator", "Deregistered MCP server: %s", name)
	return true, nil
}

// clearRoutesLocked drops the solo tool and prompt names (nameMapping) and
// the resource providers (resourceMappings) that route to serverName. A URI
// another server still provides keeps that provider. Caller must hold nameMu.
func (r *ServerRegistry) clearRoutesLocked(serverName string) {
	for exposed, m := range r.nameMapping {
		if m.serverName == serverName {
			delete(r.nameMapping, exposed)
		}
	}
	for exposed, providers := range r.resourceMappings {
		kept := make([]resolvedName, 0, len(providers))
		for _, p := range providers {
			if p.serverName != serverName {
				kept = append(kept, p)
			}
		}
		switch {
		case len(kept) == 0:
			delete(r.resourceMappings, exposed)
		case len(kept) < len(providers):
			r.resourceMappings[exposed] = kept
		}
	}
}

// GetClient returns the MCP client for a specific registered server.
//
// This method provides access to the underlying MCP client for direct communication
// with a specific server. The client can be used to execute tools, read resources,
// or retrieve prompts from the server.
//
// Args:
//   - name: Unique identifier of the server
//
// Returns the MCP client interface and nil error if successful.
// Returns nil client and an error if the server is not found or not connected.
func (r *ServerRegistry) GetClient(name string) (MCPClient, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	info, exists := r.servers[name]
	if !exists {
		return nil, fmt.Errorf("server %s not found", name)
	}

	// IsConnected can report true from the service registry's active state while
	// the client pointer is momentarily absent (a reconnect flips state to active
	// before the replacement client is assigned). A nil client is unusable, and
	// callers dispatch on it directly, so returning it panics them.
	if info.Client == nil {
		return nil, fmt.Errorf("server %s has no active client", name)
	}

	if !info.IsConnected() {
		return nil, fmt.Errorf("server %s is not connected", name)
	}

	return info.Client, nil
}

// GetAllTools returns a consolidated list of all tools from all connected servers.
//
// Tools from servers that share a non-empty spec.family are grouped under a
// single exposed name ({musterPrefix}_{family}_{toolName}) with a required
// "server" enum parameter selecting the providing instance. Tools from
// servers without a family fall back to per-server prefixing
// ({musterPrefix}_{serverPrefix}_{originalName}).
//
// Per ADR-008, servers in auth_required state do NOT contribute any tools.
// Users must use core_auth_login to authenticate before server tools become visible.
//
// Returns a slice of MCP tools ready for exposure through the aggregator.
func (r *ServerRegistry) GetAllTools() []mcp.Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var contributions []serverToolContribution
	connectedCount := 0
	authRequiredCount := 0

	for serverName, info := range r.servers {
		// Per ADR-008: Servers requiring authentication do NOT expose any tools
		// Users must use core_auth_login to authenticate first
		if info.RequiresSessionAuth() {
			authRequiredCount++
			logging.Debug("Aggregator", "Server %s requires auth, no tools exposed (use core_auth_login)", serverName)
			continue
		}

		if !info.IsConnected() {
			// A registered server that is not connected exposes nothing.
			// It still takes part in the assembly with an empty tool set so
			// that any family routing entries it contributed while it was
			// connected are withdrawn (see assembleExposedTools).
			logging.Debug("Aggregator", "Server %s is not connected, skipping tools", serverName)
			contributions = append(contributions, emptyContribution(serverName, info))
			continue
		}
		connectedCount++

		info.mu.RLock()
		toolsCopy := append([]mcp.Tool(nil), info.Tools...)
		info.mu.RUnlock()

		contributions = append(contributions, serverToolContribution{
			serverName: serverName,
			family:     cloneFamily(info.Family),
			tools:      toolsCopy,
		})
		logging.Debug("Aggregator", "Server %s has %d tools", serverName, len(toolsCopy))
	}

	allTools := r.assembleExposedTools(contributions)
	logging.Debug("Aggregator", "GetAllTools: returning %d tools from %d connected servers (%d servers require auth, use core_auth_login)",
		len(allTools), connectedCount, authRequiredCount)

	return allTools
}

// emptyContribution is the contribution of a registered server that currently
// offers no tools to the listing being assembled: it is not connected, or its
// service is down. Passing it through assembleExposedTools (rather than
// skipping the server) is what withdraws the server's family routing entries.
func emptyContribution(serverName string, info *ServerInfo) serverToolContribution {
	return serverToolContribution{
		serverName: serverName,
		family:     cloneFamily(info.Family),
	}
}

// serverToolContribution carries one server's tool contribution into the
// family-aware assembly pipeline used by GetAllTools / GetAllToolsForSession.
type serverToolContribution struct {
	serverName string
	family     *api.MCPServerFamily
	tools      []mcp.Tool
}

// assembleExposedTools turns a set of per-server tool contributions into the
// flat exposed list, applying family grouping, and brings the familyMappings
// index in line with what the contributing servers offer right now.
//
// The index is process-global while a contribution set may be
// session-scoped (GetAllToolsForSession only carries the servers the session
// is authenticated to), so the sync is scoped to the contributing servers:
// each of them has its provider entries replaced by the family tools it
// contributed in this pass -- entries for tools it no longer offers are
// dropped, and a bucket left without providers is removed -- while providers
// belonging to servers that did not take part in this pass are left alone.
// That keeps one session's listing from erasing another session's view of
// the family (PR #670) without letting a member that re-lists fewer tools
// keep advertising the ones it dropped (#1162). A server that contributes
// an empty tool set therefore withdraws all of its entries; Deregister
// removes them for servers that leave the registry altogether.
//
// Family grouping rules:
//   - Servers without a family always emit per-server prefixed tools.
//   - Family-level invariants are checked first against the global
//     serverFamilies state: any family whose members declare different
//     family.instanceArg falls back ENTIRELY to per-server prefixing for
//     all its tools — independent of whether their tool sets overlap.
//   - A family tool groups by name and input schema, never by description:
//     members whose tool differs only in its own or its arguments'
//     descriptions share one exposed tool carrying the most common
//     description (see toolset.SplitFamilyTool). When members' input schemas accept
//     different arguments, the largest schema group keeps the
//     family name and every other member falls back to per-server prefixing
//     for that tool; other tools in the family still group.
//   - Tools in a non-fallback family emit a single exposed tool per
//     original tool name with a required instance-selector enum.
func (r *ServerRegistry) assembleExposedTools(contributions []serverToolContribution) []mcp.Tool {
	tools, pass := r.assembleExposedToolsPass(contributions)
	r.applyRouting(pass)
	return tools
}

// assembleExposedToolsPass is assembleExposedTools without its writes to the
// routing tables: it returns them as a routingPass for the caller to apply
// (applyRouting), now and again whenever the listing is served from the
// session catalogue cache.
func (r *ServerRegistry) assembleExposedToolsPass(contributions []serverToolContribution) ([]mcp.Tool, *routingPass) {
	pass := &routingPass{}
	r.nameMu.RLock()
	familyFallback := r.familyFallbackStatusLocked()
	r.nameMu.RUnlock()

	// Sort contributions by serverName so emission order is independent of
	// the map iteration order in GetAllTools / GetAllToolsForSession.
	// Without this, two successive tools/list calls can return the same set
	// of tools in different orders, surfacing as spurious tools/list_changed
	// diffs and flaky downstream assertions.
	slices.SortFunc(contributions, func(a, b serverToolContribution) int {
		return strings.Compare(a.serverName, b.serverName)
	})

	type familyKey struct {
		family   string
		toolName string
	}
	type familyEntry struct {
		servers     []string
		tools       []mcp.Tool // parallel to servers
		instanceArg string
	}

	familyBuckets := make(map[familyKey]*familyEntry)
	var soloTools []mcp.Tool

	// contributed records, per contributing server, the exposed family names
	// it provides in this pass. Every contributing server gets an entry --
	// an empty set for servers outside a family, in a fallback family, or
	// offering no tools -- so syncFamilyIndex can tell "took part and offers
	// nothing" (withdraw its providers) from "not part of this pass" (leave
	// its providers alone).
	contributed := make(map[string]map[string]struct{}, len(contributions))
	var emissions []familyEmission

	for _, c := range contributions {
		if _, seen := contributed[c.serverName]; !seen {
			contributed[c.serverName] = make(map[string]struct{})
		}
		inFallbackFamily := c.family != nil && c.family.Name != "" && familyFallback[c.family.Name]
		if c.family == nil || c.family.Name == "" || inFallbackFamily {
			for _, tool := range c.tools {
				exposedTool := tool
				exposedTool.Name = pass.exposeTool(r, c.serverName, tool.Name)
				toolset.SetToolOrigin(&exposedTool, toolset.ToolOrigin{Kind: toolset.OriginKindTool, Server: c.serverName, Tool: tool.Name})
				soloTools = append(soloTools, exposedTool)
			}
			continue
		}
		for _, tool := range c.tools {
			key := familyKey{family: c.family.Name, toolName: tool.Name}
			entry, ok := familyBuckets[key]
			if !ok {
				familyBuckets[key] = &familyEntry{
					servers:     []string{c.serverName},
					tools:       []mcp.Tool{tool},
					instanceArg: c.family.InstanceArg,
				}
				continue
			}
			entry.servers = append(entry.servers, c.serverName)
			entry.tools = append(entry.tools, tool)
		}
	}

	// Sort family bucket keys so family-grouped tools are emitted in a
	// stable order across calls. familyBuckets is a Go map and its native
	// iteration order is randomized.
	familyKeys := make([]familyKey, 0, len(familyBuckets))
	for k := range familyBuckets {
		familyKeys = append(familyKeys, k)
	}
	slices.SortFunc(familyKeys, func(a, b familyKey) int {
		if c := strings.Compare(a.family, b.family); c != 0 {
			return c
		}
		return strings.Compare(a.toolName, b.toolName)
	})

	for _, key := range familyKeys {
		entry := familyBuckets[key]
		if instanceArgCollides(entry.tools, entry.instanceArg) {
			logging.Warn("Aggregator",
				"family %q tool %q already declares an input property named %q on at least one contributor; family.instanceArg collides — falling back to per-server prefixing for this tool",
				key.family, key.toolName, entry.instanceArg)
			soloTools = append(soloTools, r.perServerTools(pass, entry.servers, entry.tools)...)
			pass.removed = append(pass.removed, r.familyExposedName(key.family, key.toolName))
			continue
		}
		group, rest := toolset.SplitFamilyTool(entry.servers, entry.tools)
		if len(rest.Servers) > 0 {
			logging.Warn("Aggregator",
				"family %q tool %q accepts different arguments on servers %v than on %v; those fall back to per-server prefixing for this tool",
				key.family, key.toolName, rest.Servers, group.Servers)
			soloTools = append(soloTools, r.perServerTools(pass, rest.Servers, rest.Tools)...)
		}

		sortedServers := append([]string(nil), group.Servers...)
		sort.Strings(sortedServers)

		// The exposed tool is the contribution of a member carrying the
		// common description, so its annotations come with it.
		description := toolset.CommonDescription(group.Tools)
		exposedTool := group.Tools[slices.IndexFunc(group.Tools, func(t mcp.Tool) bool { return t.Description == description })]
		exposedTool.Name = r.familyExposedName(key.family, key.toolName)
		toolset.SetFamilyMembers(&exposedTool, entry.instanceArg, sortedServers)
		// The exposed name carries the family, so the family is the owning
		// server; the members are recorded so server:<member> selects it on that
		// member.
		toolset.SetToolOrigin(&exposedTool, toolset.ToolOrigin{Kind: toolset.OriginKindTool, Server: key.family, Servers: sortedServers, InstanceArg: entry.instanceArg, Tool: key.toolName})

		soloTools = append(soloTools, exposedTool)
		for _, sn := range sortedServers {
			contributed[sn][exposedTool.Name] = struct{}{}
		}
		emissions = append(emissions, familyEmission{
			exposedName:  exposedTool.Name,
			originalName: key.toolName,
			family:       key.family,
			instanceArg:  entry.instanceArg,
			servers:      sortedServers,
		})
	}

	pass.contributed, pass.emissions = contributed, emissions
	return soloTools, pass
}

// familyEmission is one family-grouped tool as emitted by a single
// assembleExposedTools pass: the exposed name, what to forward to the
// backends, and which of the contributing servers provide it.
type familyEmission struct {
	exposedName  string
	originalName string
	family       string
	instanceArg  string
	servers      []string
}

// applyServerRegistrationLocked records the server's prefix and declared
// family in the registry's name tables, and — if adding this server tips
// its family into instanceArg divergence — purges any stale family-grouped
// routing entries and emits a single state-change warning. Used by both
// Register and RegisterPendingAuth so the family-conflict surface is
// identical for stdio and OAuth servers. Caller must NOT hold nameMu.
func (r *ServerRegistry) applyServerRegistrationLocked(name, toolPrefix string, family *api.MCPServerFamily) {
	r.nameMu.Lock()
	r.setServerPrefixLocked(name, toolPrefix)
	r.setServerFamilyLocked(name, family)
	var (
		fallbackTriggered bool
		fallbackMembers   []string
	)
	if family != nil && family.Name != "" {
		if r.familyFallbackStatusLocked()[family.Name] {
			r.purgeFamilyFromIndexLocked(family.Name)
			fallbackTriggered = true
			fallbackMembers = r.familyMembersLocked(family.Name)
		}
	}
	r.nameMu.Unlock()
	if fallbackTriggered {
		logging.Warn("Aggregator",
			"family %q has divergent family.instanceArg across members %v; falling back to per-server prefixing for the entire family",
			family.Name, fallbackMembers)
	}
}

// familyFallbackStatusLocked returns the set of family names whose declared
// members disagree on family.instanceArg. Detection is global (driven by
// serverFamilies), so a family-level fallback fires even when no two members
// happen to share a tool name. Caller must hold nameMu (read or write).
//
// This function is pure — the divergence warning is emitted at state change
// in Register/RegisterPendingAuth, not on every tools/list call.
func (r *ServerRegistry) familyFallbackStatusLocked() map[string]bool {
	seenInstanceArg := make(map[string]string)
	fallback := make(map[string]bool)
	for _, f := range r.serverFamilies {
		if f == nil || f.Name == "" {
			continue
		}
		if existing, ok := seenInstanceArg[f.Name]; ok {
			if existing != f.InstanceArg {
				fallback[f.Name] = true
			}
			continue
		}
		seenInstanceArg[f.Name] = f.InstanceArg
	}
	return fallback
}

// familyMembersLocked returns the sorted list of server names declaring the
// given family.Name. Caller must hold nameMu.
func (r *ServerRegistry) familyMembersLocked(familyName string) []string {
	var members []string
	for serverName, f := range r.serverFamilies {
		if f != nil && f.Name == familyName {
			members = append(members, serverName)
		}
	}
	sort.Strings(members)
	return members
}

// syncFamilyIndex brings the family routing index in line with one
// assembleExposedTools pass. contributed maps every server that took part in
// the pass to the exposed family names it provides; emissions are the
// family-grouped tools the pass produced.
//
// For each emission the providers are upserted: a contributing server's
// entry is replaced (so a renamed original tool routes correctly) and servers
// not yet in the bucket are appended. Then every bucket is pruned of
// providers that belong to a contributing server but are not among that
// server's contributed names -- the tools the server stopped offering -- and
// buckets left without providers are deleted. Providers of servers absent
// from contributed (other sessions' members in a per-session pass, or
// auth-required servers in the global pass) are never touched.
//
// Caller must NOT hold nameMu.
func (r *ServerRegistry) syncFamilyIndex(contributed map[string]map[string]struct{}, emissions []familyEmission) {
	r.nameMu.Lock()
	defer r.nameMu.Unlock()

	for _, e := range emissions {
		bucket, ok := r.familyMappings[e.exposedName]
		if !ok {
			bucket = &familyBucket{}
			r.familyMappings[e.exposedName] = bucket
		}
		bucket.family = e.family
		bucket.instanceArg = e.instanceArg
		for _, sn := range e.servers {
			entry := resolvedName{serverName: sn, originalName: e.originalName, itemType: metatools.ItemKindTool}
			replaced := false
			for i, p := range bucket.providers {
				if p.serverName == sn {
					bucket.providers[i] = entry
					replaced = true
					break
				}
			}
			if !replaced {
				bucket.providers = append(bucket.providers, entry)
			}
		}
	}

	for exposed, bucket := range r.familyMappings {
		filtered := bucket.providers[:0]
		for _, p := range bucket.providers {
			names, tookPart := contributed[p.serverName]
			if tookPart {
				if _, offers := names[exposed]; !offers {
					continue
				}
			}
			filtered = append(filtered, p)
		}
		if len(filtered) == 0 {
			delete(r.familyMappings, exposed)
			continue
		}
		bucket.providers = filtered
	}
}

// perServerTools returns the given tools renamed with per-server exposed
// prefixes (one per servers[i]/tools[i] pair). Used by the per-tool
// fallback branches in assembleExposedTools so divergence-of-any-kind
// handlers share one emission shape. Caller must NOT hold nameMu (because
// ExposedToolName acquires it).
func (r *ServerRegistry) perServerTools(pass *routingPass, servers []string, tools []mcp.Tool) []mcp.Tool {
	out := make([]mcp.Tool, len(servers))
	for i, srv := range servers {
		out[i] = tools[i]
		out[i].Name = pass.exposeTool(r, srv, tools[i].Name)
	}
	return out
}

// purgeFamilyFromIndexLocked removes every family-grouped routing entry
// whose bucket belongs to the given family.Name. Used when a family
// transitions into fallback so stale family-prefixed names cannot keep
// routing through a no-longer-valid grouping. Caller must hold nameMu.
func (r *ServerRegistry) purgeFamilyFromIndexLocked(familyName string) {
	for exposed, bucket := range r.familyMappings {
		if bucket.family == familyName {
			delete(r.familyMappings, exposed)
		}
	}
}

// instanceArgCollides reports whether instanceArg matches a property name on
// any contributing tool's InputSchema. The collision is asymmetric: server A's
// tool can lack the property while server B's tool declares it, in which case
// grouping would still silently overwrite B's declaration. Check every
// contributor, not just the first.
func instanceArgCollides(tools []mcp.Tool, instanceArg string) bool {
	if instanceArg == "" {
		return false
	}
	for _, t := range tools {
		if _, ok := t.InputSchema.Properties[instanceArg]; ok {
			return true
		}
	}
	return false
}

// cloneFamily returns a deep copy of the given family pointer, or nil.
func cloneFamily(f *api.MCPServerFamily) *api.MCPServerFamily {
	if f == nil {
		return nil
	}
	clone := *f
	return &clone
}

// GetAllResources returns a consolidated list of all resources from all connected servers.
//
// This method aggregates resources from all registered and connected servers, applying
// intelligent prefixing to resource URIs to avoid conflicts. Only servers that are
// currently connected contribute their resources to the result.
//
// Returns a slice of MCP resources ready for exposure through the aggregator.
func (r *ServerRegistry) GetAllResources() []mcp.Resource {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var allResources []mcp.Resource

	for serverName, info := range r.servers {
		if !info.IsConnected() {
			continue
		}

		info.mu.RLock()
		for _, resource := range info.Resources {
			// Apply smart prefixing to resource URIs
			exposedResource := resource
			exposedResource.URI = r.ExposedResourceURI(serverName, resource.URI)
			allResources = append(allResources, exposedResource)
		}
		info.mu.RUnlock()
	}

	return allResources
}

// GetAllPrompts returns a consolidated list of all prompts from all connected servers.
//
// This method aggregates prompts from all registered and connected servers, applying
// intelligent prefixing to avoid name conflicts. Only servers that are currently
// connected contribute their prompts to the result.
//
// Returns a slice of MCP prompts ready for exposure through the aggregator.
func (r *ServerRegistry) GetAllPrompts() []mcp.Prompt {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var allPrompts []mcp.Prompt

	for serverName, info := range r.servers {
		if !info.IsConnected() {
			continue
		}

		info.mu.RLock()
		for _, prompt := range info.Prompts {
			// Apply smart prefixing to prompt names
			exposedPrompt := prompt
			exposedPrompt.Name = r.ExposedPromptName(serverName, prompt.Name)
			allPrompts = append(allPrompts, exposedPrompt)
		}
		info.mu.RUnlock()
	}

	return allPrompts
}

// ResolveToolName resolves an exposed (prefixed) tool name back to its source server and original name.
//
// This method is used when a tool call is received to determine which server should
// handle the request and what the original tool name was before prefixing. For
// family-grouped tools where multiple servers provide the same exposed name,
// callers must specify which server via ResolveToolNameForServer instead; this
// method returns an error noting that the "server" parameter is required.
//
// Args:
//   - exposedName: The prefixed tool name as seen by clients
//
// Returns the server name, original tool name, and nil error if resolution succeeds.
// Returns empty strings and an error if the name cannot be resolved, is ambiguous
// (family-grouped with multiple providers), or refers to a different item type.
func (r *ServerRegistry) ResolveToolName(exposedName string) (serverName, originalName string, err error) {
	r.nameMu.RLock()
	bucket := r.familyMappings[exposedName]
	m, soloOK := r.nameMapping[exposedName]
	r.nameMu.RUnlock()

	if bucket != nil && len(bucket.providers) > 1 {
		names := make([]string, len(bucket.providers))
		for i, p := range bucket.providers {
			names[i] = p.serverName
		}
		sort.Strings(names)
		return "", "", fmt.Errorf("tool %s is provided by family %s on servers %s; the %q parameter is required",
			exposedName, bucket.family, strings.Join(names, ", "), bucket.instanceArg)
	}
	if bucket != nil && len(bucket.providers) == 1 {
		return bucket.providers[0].serverName, bucket.providers[0].originalName, nil
	}
	if !soloOK {
		return "", "", fmt.Errorf("unknown name: %s", exposedName)
	}
	if m.itemType != metatools.ItemKindTool {
		return "", "", fmt.Errorf("name %s is a %s, not a tool", exposedName, m.itemType)
	}
	return m.serverName, m.originalName, nil
}

// ResolveToolNameForServer resolves a family-grouped or per-server exposed
// tool name when the caller already specified which backend server to route
// to (via the injected "server" arg). The returned originalName is the
// per-server tool name to forward to the backend.
//
// Returns an error if the exposed name is unknown OR if the requested
// serverName is not among the providers (for family tools) or not the owning
// server (for solo tools). Crucially, ambiguous family tools resolve here
// when given an explicit server, instead of falling back to legacy mappings.
func (r *ServerRegistry) ResolveToolNameForServer(exposedName, serverName string) (originalName string, err error) {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	if bucket, ok := r.familyMappings[exposedName]; ok {
		for _, p := range bucket.providers {
			if p.serverName == serverName {
				return p.originalName, nil
			}
		}
		available := make([]string, len(bucket.providers))
		for i, p := range bucket.providers {
			available[i] = p.serverName
		}
		sort.Strings(available)
		return "", fmt.Errorf("tool %s is not available on server %q (available: %s)",
			exposedName, serverName, strings.Join(available, ", "))
	}
	m, ok := r.nameMapping[exposedName]
	if !ok {
		return "", fmt.Errorf("unknown name: %s", exposedName)
	}
	if m.itemType != metatools.ItemKindTool {
		return "", fmt.Errorf("name %s is a %s, not a tool", exposedName, m.itemType)
	}
	if m.serverName != serverName {
		return "", fmt.Errorf("tool %s belongs to server %q, not %q", exposedName, m.serverName, serverName)
	}
	return m.originalName, nil
}

// IsFamilyTool reports whether the given exposed name is family-grouped
// (i.e. provided by one or more servers sharing a spec.family). Returns
// false for solo tools, core tools, and unknown names.
func (r *ServerRegistry) IsFamilyTool(exposedName string) bool {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	_, ok := r.familyMappings[exposedName]
	return ok
}

// FamilyOfExposedName returns the declared family whose exposed name space
// ({musterPrefix}_{family}_...) the given tool name falls into, or "" when no
// registered server declares such a family or the family has fallen back to
// per-server prefixing. It answers from the declarations alone, so it also
// knows names the routing index holds no entry for yet: a family tool of
// auth-protected members enters the index only when a session that is
// authenticated to them lists tools.
func (r *ServerRegistry) FamilyOfExposedName(exposedName string) string {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	return r.familyOfExposedNameLocked(exposedName)
}

// familyOfExposedNameLocked is FamilyOfExposedName under nameMu.
func (r *ServerRegistry) familyOfExposedNameLocked(exposedName string) string {
	fallback := r.familyFallbackStatusLocked()
	var match string
	for _, f := range r.serverFamilies {
		if f == nil || f.Name == "" || fallback[f.Name] || len(f.Name) <= len(match) {
			continue
		}
		if strings.HasPrefix(exposedName, r.musterPrefix+"_"+f.Name+"_") {
			match = f.Name
		}
	}
	return match
}

// ServersInNameSpaceOf returns the servers an exposed tool name could belong
// to, from the registry's declarations alone: the servers whose prefix the name
// carries (x_<prefix>_...), and the members of the family whose name space it
// lies in -- narrowed to the one member the call's instance argument selects
// when args carry it. Unlike ResolveToolName it needs no listing to have
// recorded the name, so a call arriving while a session's servers are still
// connecting can be held for exactly the servers that could own the name
// (#1226). The result is sorted; a name no server could own yields none.
func (r *ServerRegistry) ServersInNameSpaceOf(exposedName string, args map[string]any) []string {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()

	owners := make(map[string]struct{})
	for name := range r.servers {
		prefix := r.serverPrefixes[name]
		if prefix == "" {
			prefix = api.MCPServerExposedPrefix(name, "")
		}
		if strings.HasPrefix(exposedName, r.musterPrefix+"_"+prefix+"_") {
			owners[name] = struct{}{}
		}
	}
	if family := r.familyOfExposedNameLocked(exposedName); family != "" {
		for name, f := range r.serverFamilies {
			if f == nil || f.Name != family {
				continue
			}
			if selected, ok := args[f.InstanceArg].(string); ok && selected != "" && selected != name {
				continue
			}
			owners[name] = struct{}{}
		}
	}

	out := make([]string, 0, len(owners))
	for name := range owners {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// FamilyInstanceArgFor returns the required instance-selector arg name for a
// family-grouped exposed tool, or empty string if the name is not family-
// grouped or unknown.
func (r *ServerRegistry) FamilyInstanceArgFor(exposedName string) string {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	if bucket, ok := r.familyMappings[exposedName]; ok {
		return bucket.instanceArg
	}
	return ""
}

// GetToolServerNames returns the set of server names that provide the given
// exposed tool name. Returns nil if the name is unknown. For family-grouped
// tools the slice has multiple entries (sorted); for solo tools a single
// entry; for prompts/resources or unmapped names, nil.
func (r *ServerRegistry) GetToolServerNames(exposedName string) []string {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	if bucket, ok := r.familyMappings[exposedName]; ok {
		out := make([]string, len(bucket.providers))
		for i, p := range bucket.providers {
			out[i] = p.serverName
		}
		sort.Strings(out)
		return out
	}
	if m, ok := r.nameMapping[exposedName]; ok && m.itemType == metatools.ItemKindTool {
		return []string{m.serverName}
	}
	return nil
}

// ResolvePromptName resolves an exposed (prefixed) prompt name back to its source server and original name.
//
// This method is used when a prompt request is received to determine which server should
// handle the request and what the original prompt name was before prefixing.
//
// Args:
//   - exposedName: The prefixed prompt name as seen by clients
//
// Returns the server name, original prompt name, and nil error if resolution succeeds.
// Returns empty strings and an error if the name cannot be resolved or refers to a different item type.
func (r *ServerRegistry) ResolvePromptName(exposedName string) (serverName, originalName string, err error) {
	r.nameMu.RLock()
	m, ok := r.nameMapping[exposedName]
	r.nameMu.RUnlock()
	if !ok {
		return "", "", fmt.Errorf("unknown name: %s", exposedName)
	}
	if m.itemType != metatools.ItemKindPrompt {
		return "", "", fmt.Errorf("name %s is a %s, not a prompt", exposedName, m.itemType)
	}
	return m.serverName, m.originalName, nil
}

// ResolveResourceName resolves an exposed (prefixed) resource URI back to its source server and original URI.
//
// This method is used when a resource read request is received to determine which server
// should handle the request and what the original resource URI was before prefixing.
//
// Args:
//   - exposedURI: The prefixed resource URI as seen by clients
//
// Returns the server name, original resource URI, and nil error if resolution succeeds.
// Returns empty strings and an error if the URI cannot be resolved, is ambiguous
// (exposed by more than one server), or refers to a different item type.
func (r *ServerRegistry) ResolveResourceName(exposedURI string) (serverName, originalURI string, err error) {
	return r.ResolveResourceNameOf(exposedURI, nil)
}

// ResolveResourceNameOf is ResolveResourceName over the servers sees accepts
// (every server when nil): a server the caller may not see neither serves the
// URI nor is named in the answer.
func (r *ServerRegistry) ResolveResourceNameOf(exposedURI string, sees func(string) bool) (serverName, originalURI string, err error) {
	r.nameMu.RLock()
	all := r.resourceMappings[exposedURI]
	m, otherKind := r.nameMapping[exposedURI]
	r.nameMu.RUnlock()

	providers := all
	if sees != nil {
		providers = nil
		for _, p := range all {
			if sees(p.serverName) {
				providers = append(providers, p)
			}
		}
	}

	switch {
	case len(providers) == 1:
		return providers[0].serverName, providers[0].originalName, nil
	case len(providers) > 1:
		names := make([]string, len(providers))
		for i, p := range providers {
			names[i] = p.serverName
		}
		sort.Strings(names)
		return "", "", fmt.Errorf("resource %s is exposed by servers %s; the %q parameter is required",
			exposedURI, strings.Join(names, ", "), resourceServerArg)
	case otherKind:
		return "", "", fmt.Errorf("URI %s is a %s, not a resource", exposedURI, m.itemType)
	default:
		return "", "", fmt.Errorf("unknown name: %s", exposedURI)
	}
}

// ResolveResourceNameForServer resolves an exposed resource URI when the caller
// has already specified which backend server to read from. This is the
// disambiguating counterpart to ResolveResourceName, mirroring
// ResolveToolNameForServer: an ambiguous URI resolves here rather than being
// guessed at.
//
// sees bounds the servers that can be used or named in the error. A nil
// predicate admits every server.
func (r *ServerRegistry) ResolveResourceNameForServer(exposedURI, serverName string, sees func(string) bool) (originalURI string, err error) {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()

	var available []string
	for _, p := range r.resourceMappings[exposedURI] {
		if sees != nil && !sees(p.serverName) {
			continue
		}
		if p.serverName == serverName {
			return p.originalName, nil
		}
		available = append(available, p.serverName)
	}
	if len(available) == 0 {
		return "", fmt.Errorf("unknown name: %s", exposedURI)
	}
	sort.Strings(available)
	return "", fmt.Errorf("resource %s is not available on server %q (available: %s)",
		exposedURI, serverName, strings.Join(available, ", "))
}

// GetResourceServerNames returns the sorted set of server names exposing the
// given resource URI, or nil if the URI is unknown. Used to attribute an
// aggregated resource listing back to its source servers.
func (r *ServerRegistry) GetResourceServerNames(exposedURI string) []string {
	r.nameMu.RLock()
	defer r.nameMu.RUnlock()

	providers, ok := r.resourceMappings[exposedURI]
	if !ok {
		return nil
	}
	out := make([]string, len(providers))
	for i, p := range providers {
		out[i] = p.serverName
	}
	sort.Strings(out)
	return out
}

// notifyUpdate sends a notification through the update channel to inform subscribers
// that the registry has been modified.
//
// This method is non-blocking - if the channel already has a pending notification,
// no additional notification is queued.
func (r *ServerRegistry) notifyUpdate() {
	select {
	case r.updateChan <- struct{}{}:
	default:
		// Channel already has a notification pending
	}
}

// GetUpdateChannel returns a read-only channel that receives notifications when
// the registry is updated.
//
// Subscribers can use this channel to react to server registrations, deregistrations,
// or capability changes. The channel is buffered with a capacity of 1 to prevent
// blocking the registry operations.
//
// Returns a receive-only channel for registry update notifications.
func (r *ServerRegistry) GetUpdateChannel() <-chan struct{} {
	return r.updateChan
}

// GetServerInfo returns detailed information about a specific registered server.
//
// This method provides access to the complete ServerInfo structure for a given
// server, including its client, cached capabilities, and connection status.
//
// Args:
//   - name: Unique identifier of the server
//
// Returns the ServerInfo pointer and true if the server exists.
// Returns nil and false if the server is not found.
func (r *ServerRegistry) GetServerInfo(name string) (*ServerInfo, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	info, exists := r.servers[name]
	return info, exists
}

// GetAllServers returns a copy of all registered server information.
//
// This method provides a snapshot of all servers currently registered with
// the registry, including both connected and disconnected servers. The returned
// map is a copy to prevent external modifications to the internal state.
//
// Returns a map of server names to their corresponding ServerInfo structures.
func (r *ServerRegistry) GetAllServers() map[string]*ServerInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Create a copy to prevent external modifications
	result := make(map[string]*ServerInfo, len(r.servers))
	maps.Copy(result, r.servers)
	return result
}

// refreshServerCapabilities queries a server for its current capabilities and updates the cache.
//
// This method fetches tools, resources, and prompts from the specified server and updates
// the cached information. It handles partial failures gracefully - if one type of capability
// cannot be retrieved, the others are still updated.
//
// Args:
//   - ctx: Context for the capability queries
//   - info: ServerInfo structure to update with fresh capabilities
//
// Returns an error when the tool query fails.
// Resource and prompt query failures are logged but not treated as errors.
func (r *ServerRegistry) refreshServerCapabilities(ctx context.Context, info *ServerInfo) error {
	tools, err := listConnectorTools(ctx, info.Client)
	if err != nil {
		return fmt.Errorf("failed to list tools: %w", err)
	}
	info.UpdateTools(tools)

	// Get resources (optional - some servers may not support resources)
	resources, err := info.Client.ListResources(ctx)
	if err != nil {
		// Resources might not be supported by this server
		logging.Debug("Aggregator", "Failed to list resources for %s: %v", info.Name, err)
		info.UpdateResources([]mcp.Resource{})
	} else {
		info.UpdateResources(resources)
	}

	// Get prompts (optional - some servers may not support prompts)
	prompts, err := info.Client.ListPrompts(ctx)
	if err != nil {
		// Prompts might not be supported by this server
		logging.Debug("Aggregator", "Failed to list prompts for %s: %v", info.Name, err)
		info.UpdatePrompts([]mcp.Prompt{})
	} else {
		info.UpdatePrompts(prompts)
	}

	// Event types (optional - only a server declaring the events extension
	// lists them; registry_events.go)
	info.UpdateEvents(listEventTypes(ctx, info.Name, info.Client))

	return nil
}

// Servers declaring resources without tools can reject tools/list.
func listConnectorTools(ctx context.Context, client MCPClient) ([]mcp.Tool, error) {
	if declaresResourcesWithoutTools(client.ServerCapabilities()) {
		return nil, nil
	}
	return client.ListTools(ctx)
}

func declaresResourcesWithoutTools(caps mcp.ServerCapabilities) bool {
	return caps.Resources != nil && caps.Tools == nil
}

// RegisterPendingAuth registers a server that is reachable but requires
// authentication before its tools can be exposed. Per ADR-008, no synthetic
// authentication tools are created — users authenticate via core_auth_login.
//
// AuthConfig in the registration may be nil; in either case the server is
// flagged as requiring per-session authentication.
//
// Registering over an existing entry (pending-auth or active) is an upsert:
// the entry's URL, ToolPrefix, Family, AuthInfo, and AuthConfig are replaced
// with the new registration values. This covers two cases:
//   - Restart after config update: the hook re-fires with the updated definition
//     while the old pending entry is still present (event_handler skips deregistration
//     for auth-required servers); the upsert propagates the new URL/issuer/prefix.
//   - Active→auth-required transition: a previously-connected server restarts into
//     a 401 before the Disconnected event deregisters the old active entry; replacing
//     it now means the event handler will skip deregistration (RequiresSessionAuth
//     will be true), keeping the pending-auth entry intact.
func (r *ServerRegistry) RegisterPendingAuth(registration PendingAuthRegistration) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if existing, exists := r.servers[registration.Name]; exists {
		if !existing.RequiresSessionAuth() {
			logging.Debug("Aggregator", "Replacing active registry entry for %s with pending-auth entry", registration.Name)
		}
		// Fall through to upsert in both cases.
	}

	authConfig := registration.AuthConfig
	if authConfig == nil {
		authConfig = &api.MCPServerAuth{}
	}

	// The probe's view of the authorization server, corrected by the
	// operator's pin: the pinned issuer is the one key for the server's
	// grants, whatever the endpoint's metadata advertises.
	authInfo := registration.AuthInfo
	if authInfo != nil {
		copied := *authInfo
		applyAuthorizationServerPin(&copied, authConfig)
		authInfo = &copied
	}

	info := &ServerInfo{
		Name:            registration.Name,
		Namespace:       registration.Namespace,
		UID:             registration.UID,
		CreatedAt:       registration.CreatedAt,
		URL:             registration.URL,
		ToolPrefix:      registration.ToolPrefix,
		Family:          cloneFamily(registration.Family),
		AuthInfo:        authInfo,
		AuthConfig:      authConfig,
		RequestMeta:     registration.RequestMeta,
		Headers:         registration.Headers,
		HeadersFrom:     registration.HeadersFrom,
		Timeout:         registration.Timeout,
		MaxCallDuration: registration.MaxCallDuration,
		RegisteredAt:    time.Now(),
	}

	r.applyServerRegistrationLocked(registration.Name, registration.ToolPrefix, registration.Family)

	r.serials++
	info.serial = r.serials
	r.servers[registration.Name] = info
	r.notifyUpdate()

	switch {
	case authConfig.ReachesPeopleWithGrant():
		// No sign-in of the server's own waits: the principal's session
		// connects with the principal's token, a person's with their grant
		// of the provider App.
		logging.Info("Aggregator", "Registered server for an organization's principal: %s (connected on its namespace's organization principal's session, and on the session of each person who sees it with their grant of provider App %s)", registration.Name, authConfig.GrantApp)
	case authConfig.ServesOrganizationPrincipal():
		// No sign-in waits: the server is connected on its namespace's
		// organization principal's session, with the principal's token.
		logging.Info("Aggregator", "Registered server for an organization's principal: %s (connected on its namespace's organization principal's session; no credential for a person)", registration.Name)
	case authConfig.ForwardToken:
		logging.Info("Aggregator", "Registered pending auth server: %s (requires auth, SSO token forwarding enabled)", registration.Name)
	default:
		logging.Info("Aggregator", "Registered pending auth server: %s (requires authentication, use core_auth_login)", registration.Name)
	}
	return nil
}

// GetAllToolsForSession returns the tools visible to a specific login session.
//
// For OAuth servers (RequiresSessionAuth), tools are read from the CapabilityStore
// keyed by session ID (token family), unless the server's service is down --
// a down server offers nothing regardless of what the cache says. For
// non-OAuth servers, tools are read from ServerInfo.Tools (same as
// GetAllTools). Family grouping is applied to the resulting union so a user
// who is authenticated against multiple instances of the same family sees a
// single deduplicated tool with the "server" enum.
func (r *ServerRegistry) GetAllToolsForSession(ctx context.Context, store oauthstore.CapabilityStore, sessionID string) []mcp.Tool {
	return r.ToolsForSessionView(sessionCapabilities(ctx, store, sessionID))
}

// ToolsForSessionView is GetAllToolsForSession over a session's view of its
// servers read already (sessionCapabilities), for a caller that brought the
// view up to date first (AggregatorServer.sessionView).
func (r *ServerRegistry) ToolsForSessionView(caps map[string]*oauthstore.Capabilities) []mcp.Tool {
	return r.ToolsForSessionViewOf(caps, nil)
}

// ToolsForSessionViewOf is ToolsForSessionView over the servers sees accepts
// (every server when sees is nil): a server the caller may not see
// contributes nothing, as if it were not registered.
func (r *ServerRegistry) ToolsForSessionViewOf(caps map[string]*oauthstore.Capabilities, sees func(serverName string) bool) []mcp.Tool {
	return r.toolsForSessionView(caps, sees, true)
}

func (r *ServerRegistry) toolsForSessionView(caps map[string]*oauthstore.Capabilities, sees func(serverName string) bool, publishRoutes bool) []mcp.Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var contributions []serverToolContribution
	for serverName, info := range r.servers {
		if sees != nil && !sees(serverName) {
			continue
		}
		if c, ok := r.sessionToolContribution(caps, serverName, info); ok {
			contributions = append(contributions, c)
		}
	}

	tools, pass := r.assembleExposedToolsPass(contributions)
	if publishRoutes {
		r.applyRouting(pass)
	}
	return tools
}

// sessionCapabilities reads what every server offered the session in one
// store read, before the caller takes the registry lock: the store is I/O
// (Valkey on an installation) and a listing used to read every server's
// entry on its own -- ~160 round trips per meta-tool call with 81
// session-authenticated servers -- while holding the lock (#1225). A nil
// store, an unknown session or a failed read all yield an empty map, which
// every caller treats as "no view of any server", as a per-server miss did.
func sessionCapabilities(ctx context.Context, store oauthstore.CapabilityStore, sessionID string) map[string]*oauthstore.Capabilities {
	if store == nil {
		return nil
	}
	caps, err := store.GetAll(ctx, sessionID)
	if err != nil {
		logging.Warn("Aggregator", "Could not read the session's capabilities from the store: %v", err)
		return nil
	}
	return caps
}

// sessionToolContribution is one server's part in a session-scoped tool
// listing: its tools for the session, an empty contribution (which withdraws
// the server's family routing entries) when the server is registered but
// unusable, or nothing at all when the session simply has no view of it.
// caps is the session's view of every server it connected, read once by
// sessionCapabilities. Caller must hold r.mu (read or write).
func (r *ServerRegistry) sessionToolContribution(caps map[string]*oauthstore.Capabilities, serverName string, info *ServerInfo) (serverToolContribution, bool) {
	if info.RequiresSessionAuth() {
		// The capability store is a cache of what the server offered
		// the session when it last connected. It outlives the server:
		// a member whose service is down (failed probe, unreachable,
		// stopped) keeps its pending-auth registry entry and its cached
		// entries, and would otherwise keep advertising tools nobody
		// can call (#1162). A down member contributes nothing and
		// withdraws its family routing entries.
		if info.IsDown() {
			return emptyContribution(serverName, info), true
		}
		c, ok := caps[serverName]
		if !ok || c == nil {
			return serverToolContribution{}, false
		}
		return serverToolContribution{
			serverName: serverName,
			family:     cloneFamily(info.Family),
			tools:      append([]mcp.Tool(nil), c.Tools...),
		}, true
	}

	if !info.IsConnected() {
		return emptyContribution(serverName, info), true
	}

	info.mu.RLock()
	toolsCopy := append([]mcp.Tool(nil), info.Tools...)
	info.mu.RUnlock()
	return serverToolContribution{
		serverName: serverName,
		family:     cloneFamily(info.Family),
		tools:      toolsCopy,
	}, true
}

// FamilyMembersForSession returns the servers declaring the given family and
// the subset whose tools the session sees -- connected members without
// session authentication, and members with cached capabilities for the
// session that are not down -- by the rule GetAllToolsForSession applies.
// Both lists are sorted.
func (r *ServerRegistry) FamilyMembersForSession(ctx context.Context, store oauthstore.CapabilityStore, sessionID, familyName string) (members, visible []string) {
	caps := sessionCapabilities(ctx, store, sessionID)

	r.mu.RLock()
	defer r.mu.RUnlock()

	for serverName, info := range r.servers {
		if info.Family == nil || info.Family.Name != familyName {
			continue
		}
		members = append(members, serverName)
		if c, ok := r.sessionToolContribution(caps, serverName, info); ok && len(c.tools) > 0 {
			visible = append(visible, serverName)
		}
	}
	sort.Strings(members)
	sort.Strings(visible)
	return members, visible
}

// GetAllResourcesForSession returns the resources visible to a specific login session.
//
// For OAuth servers, resources are read from the CapabilityStore (one read
// for the whole session).
// For non-OAuth servers, resources are read from ServerInfo.Resources.
//
// Each entry is tagged with its source server: resource URIs are not prefixed
// when they carry a scheme, so the URI alone does not identify where the
// resource came from, and two servers may expose the same one.
func (r *ServerRegistry) GetAllResourcesForSession(ctx context.Context, store oauthstore.CapabilityStore, sessionID string) []api.ResourceOrigin {
	return r.ResourcesForSessionView(sessionCapabilities(ctx, store, sessionID))
}

// ResourcesForSessionView is GetAllResourcesForSession over a session's view
// read already, like ToolsForSessionView.
func (r *ServerRegistry) ResourcesForSessionView(caps map[string]*oauthstore.Capabilities) []api.ResourceOrigin {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var allResources []api.ResourceOrigin

	appendResources := func(serverName string, resources []mcp.Resource) {
		for _, resource := range resources {
			exposedResource := resource
			exposedResource.URI = r.ExposedResourceURI(serverName, resource.URI)
			allResources = append(allResources, api.ResourceOrigin{
				Resource: exposedResource,
				Server:   serverName,
			})
		}
	}

	for serverName, info := range r.servers {
		if info.RequiresSessionAuth() {
			if info.IsDown() {
				continue
			}
			c, ok := caps[serverName]
			if !ok || c == nil {
				continue
			}
			appendResources(serverName, c.Resources)
			continue
		}

		if !info.IsConnected() {
			continue
		}

		info.mu.RLock()
		appendResources(serverName, info.Resources)
		info.mu.RUnlock()
	}

	return allResources
}

// GetAllPromptsForSession returns the prompts visible to a specific login session.
//
// For OAuth servers, prompts are read from the CapabilityStore (one read for
// the whole session).
// For non-OAuth servers, prompts are read from ServerInfo.Prompts.
func (r *ServerRegistry) GetAllPromptsForSession(ctx context.Context, store oauthstore.CapabilityStore, sessionID string) []api.PromptOrigin {
	return r.PromptsForSessionView(sessionCapabilities(ctx, store, sessionID))
}

// PromptsForSessionView is GetAllPromptsForSession over a session's view read
// already, like ToolsForSessionView.
func (r *ServerRegistry) PromptsForSessionView(caps map[string]*oauthstore.Capabilities) []api.PromptOrigin {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var allPrompts []api.PromptOrigin

	appendPrompts := func(serverName string, prompts []mcp.Prompt) {
		for _, prompt := range prompts {
			exposedPrompt := prompt
			exposedPrompt.Name = r.ExposedPromptName(serverName, prompt.Name)
			allPrompts = append(allPrompts, api.PromptOrigin{
				Prompt: exposedPrompt,
				Server: serverName,
			})
		}
	}

	for serverName, info := range r.servers {
		if info.RequiresSessionAuth() {
			if info.IsDown() {
				continue
			}
			c, ok := caps[serverName]
			if !ok || c == nil {
				continue
			}
			appendPrompts(serverName, c.Prompts)
			continue
		}

		if !info.IsConnected() {
			continue
		}

		info.mu.RLock()
		appendPrompts(serverName, info.Prompts)
		info.mu.RUnlock()
	}

	return allPrompts
}

// GetOAuthServers returns a list of servers that require OAuth authentication.
func (r *ServerRegistry) GetOAuthServers() []*ServerInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var servers []*ServerInfo
	for _, info := range r.servers {
		if info.RequiresSessionAuth() {
			servers = append(servers, info)
		}
	}
	return servers
}

// IsOAuthServer checks if a server requires OAuth authentication.
func (r *ServerRegistry) IsOAuthServer(serverName string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	info, exists := r.servers[serverName]
	if !exists {
		return false
	}
	return info.RequiresSessionAuth()
}
