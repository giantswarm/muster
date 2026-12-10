package aggregator

import (
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/config"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// sessionCatalogueTTL is how long a session's catalogue is served from the
// cache at most. Every input of the catalogue is part of its key, so a change
// misses the cache at once; the TTL is the backstop for a change that reaches
// none of them. The integration test harness may lower it.
var sessionCatalogueTTL = config.DurationFromEnv("MUSTER_SESSION_CATALOGUE_TTL", 30*time.Second)

const (
	// sessionCatalogueMaxEntries bounds the sessions whose catalogue is kept;
	// past it the oldest entry goes.
	sessionCatalogueMaxEntries = 256
	// sessionCatalogueBuildTimeout bounds a build shared by several callers:
	// it runs on a context none of them cancels.
	sessionCatalogueBuildTimeout = 30 * time.Second
)

// sessionCatalogue keeps each session's catalogue before its approvals are
// resolved -- its servers' tools as the registry assembles them from the
// session's capability entries, muster's core tools and the workflows'
// derived read-only hints -- so a discovery call does not assemble it again
// (decode the session's documents, group families, fingerprint schemas) when
// nothing it was built from changed.
//
// The key holds every input of the build: the session and the person, the
// servers the caller may see, a digest of the session's capability entries
// (read from the store on every call, so a sign-in, a sign-out or a re-listing
// on any replica changes it), the core catalogue's generation, and a digest
// of the registry (entries, service states, tool lists, backend changes,
// prefixes and families). A cached catalogue is served only under an equal
// key, so it is always what a build would return now. Approvals are not
// cached: they are resolved on every call from live settings.
//
// Concurrent callers with the same key share one build. A build that read a
// view with entries listed before their backend changed is served but not
// cached, and a build whose key changed while it ran is stored under the key
// read before it started, which no later call matches.
type sessionCatalogue struct {
	mu      sync.Mutex
	entries map[string]*sessionCatalogueEntry
	flights map[sessionCatalogueFlightKey]*sessionCatalogueFlight
	now     func() time.Time
	ttl     time.Duration
	max     int
	// waiting is called when a caller has joined a build (joined) or
	// started one (tests).
	waiting func(joined bool)
}

// sessionCatalogueKey is everything but the registry a session's catalogue
// is built from.
type sessionCatalogueKey struct {
	subject    string
	visibility string
	caps       [sha256.Size]byte
	core       coreStamp
}

// sessionCatalogueEntry is one session's cached catalogue.
type sessionCatalogueEntry struct {
	key      sessionCatalogueKey
	registry registryStamp
	tools    []mcp.Tool
	pass     *routingPass
	builtAt  time.Time
}

// sessionCatalogueFlightKey identifies a build callers may share.
type sessionCatalogueFlightKey struct {
	sessionID string
	key       sessionCatalogueKey
	registry  registryStamp
}

// sessionCatalogueFlight is a build in flight.
type sessionCatalogueFlight struct {
	done  chan struct{}
	tools []mcp.Tool
}

// sessionCatalogueBuild is one build of a session's catalogue.
type sessionCatalogueBuild struct {
	tools    []mcp.Tool
	assembly sessionAssembly
	// cacheable is false when the build read no complete view.
	cacheable bool
}

func newSessionCatalogue() *sessionCatalogue {
	return &sessionCatalogue{
		entries: map[string]*sessionCatalogueEntry{},
		flights: map[sessionCatalogueFlightKey]*sessionCatalogueFlight{},
		now:     clock.Now,
		ttl:     sessionCatalogueTTL,
		max:     sessionCatalogueMaxEntries,
	}
}

// cachedSessionTools returns the session's catalogue before approvals from
// the cache, or built and cached, and false when the call is not one the
// cache serves: no cache, an organization principal, a store that cannot
// stamp a session, a failed read, or a core catalogue being rebuilt.
func (a *AggregatorServer) cachedSessionTools(ctx context.Context, sessionID string, wait readyWait) ([]mcp.Tool, bool) {
	c := a.sessionCatalogue
	if c == nil {
		return nil, false
	}
	if _, isPrincipal := api.OrganizationPrincipalFromContext(ctx); isPrincipal {
		return nil, false
	}
	stamper, ok := a.capabilityStore.(oauthstore.CapabilityStamper)
	if !ok {
		return nil, false
	}
	// The first listing of the process, or the first after a definition
	// changed, waits for the core catalogue as a build would.
	a.coreTools()
	core, valid := a.core.stamp()
	if !valid {
		return nil, false
	}
	caps, err := stamper.Stamp(ctx, sessionID)
	if err != nil {
		logging.Warn("Aggregator", "Could not stamp the session's capabilities, building its catalogue: %v", err)
		return nil, false
	}
	view := api.CallerVisibility(ctx)
	key := sessionCatalogueKey{
		subject:    getUserSubjectFromContext(ctx),
		visibility: visibilityKey(view),
		caps:       caps,
		core:       core,
	}
	return c.get(ctx, a.registry, sessionID, key, func(buildCtx context.Context) sessionCatalogueBuild {
		return a.buildSessionCatalogue(buildCtx, sessionID, view, wait)
	})
}

// buildSessionCatalogue builds the session's catalogue before approvals, as
// ListToolsForContext does without the cache.
func (a *AggregatorServer) buildSessionCatalogue(ctx context.Context, sessionID string, view api.ServerVisibility, wait readyWait) sessionCatalogueBuild {
	caps, err := a.capabilityStore.GetAll(ctx, sessionID)
	if err != nil {
		logging.Warn("Aggregator", "Could not read the session's capabilities from the store: %v", err)
		caps = nil
	}
	a.freshenSessionView(ctx, sessionID, caps, wait)
	assembly := a.registry.AssembleSessionTools(caps, seesFunc(view))
	coreTools, workflowSteps := a.coreTools()
	tools := make([]mcp.Tool, 0, len(assembly.tools)+len(coreTools))
	tools = append(tools, assembly.tools...)
	tools = append(tools, coreTools...)
	deriveWorkflowReadOnlyHints(tools, workflowSteps)
	return sessionCatalogueBuild{tools: tools, assembly: assembly, cacheable: err == nil && assembly.current}
}

// get serves the session's catalogue under key from the cache when the
// registry still has the entry's stamp, replaying the entry's routing writes,
// and otherwise joins or starts the build of it.
func (c *sessionCatalogue) get(ctx context.Context, registry *ServerRegistry, sessionID string, key sessionCatalogueKey, build func(context.Context) sessionCatalogueBuild) ([]mcp.Tool, bool) {
	c.mu.Lock()
	entry := c.entries[sessionID]
	fresh := entry != nil && entry.key == key && c.now().Sub(entry.builtAt) < c.ttl
	c.mu.Unlock()
	if fresh && registry.ReplayIfStamped(entry.registry, entry.pass) {
		return append([]mcp.Tool(nil), entry.tools...), true
	}

	flightKey := sessionCatalogueFlightKey{sessionID: sessionID, key: key, registry: registry.CatalogueStamp()}
	c.mu.Lock()
	flight, joined := c.flights[flightKey]
	if !joined {
		flight = &sessionCatalogueFlight{done: make(chan struct{})}
		c.flights[flightKey] = flight
		buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCatalogueBuildTimeout)
		go func() {
			defer cancel()
			c.land(flightKey, flight, build(buildCtx))
		}()
	}
	c.mu.Unlock()
	if c.waiting != nil {
		c.waiting(joined)
	}

	select {
	case <-flight.done:
		return append([]mcp.Tool(nil), flight.tools...), true
	case <-ctx.Done():
		return nil, true
	}
}

// land ends a flight with its build, caching the build when it may be.
func (c *sessionCatalogue) land(flightKey sessionCatalogueFlightKey, flight *sessionCatalogueFlight, built sessionCatalogueBuild) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.flights, flightKey)
	flight.tools = built.tools
	defer close(flight.done)
	if !built.cacheable {
		delete(c.entries, flightKey.sessionID)
		return
	}
	c.entries[flightKey.sessionID] = &sessionCatalogueEntry{
		key:      flightKey.key,
		registry: built.assembly.stamp,
		tools:    built.tools,
		pass:     built.assembly.pass,
		builtAt:  c.now(),
	}
	c.evictLocked()
}

// evictLocked drops expired entries once the cache is full, then the oldest
// until it fits. Caller holds c.mu.
func (c *sessionCatalogue) evictLocked() {
	if len(c.entries) <= c.max {
		return
	}
	now := c.now()
	for sessionID, e := range c.entries {
		if now.Sub(e.builtAt) >= c.ttl {
			delete(c.entries, sessionID)
		}
	}
	for len(c.entries) > c.max {
		oldest := ""
		for sessionID, e := range c.entries {
			if oldest == "" || e.builtAt.Before(c.entries[oldest].builtAt) {
				oldest = sessionID
			}
		}
		delete(c.entries, oldest)
	}
}

// forget drops a session's cached catalogue.
func (c *sessionCatalogue) forget(sessionID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, sessionID)
}
