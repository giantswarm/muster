package aggregator

import (
	"context"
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
	// past it the oldest entry goes. A catalogue of an installation-shaped
	// session holds about 300 KB of its own (BenchmarkSessionCatalogueHeap
	// PerEntry), so the cache holds about 20 MB at most.
	sessionCatalogueMaxEntries = 64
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
// servers the caller may see, the stamp of the session's capability entries
// the build read (each call reads the store's current stamp, so a sign-in, a
// sign-out or a re-listing on any replica changes it), the core catalogue's
// generation, and a digest of the registry over the servers the caller sees
// (servers, service state changes, tool lists, backend changes, prefixes and
// families). A cached catalogue is
// served only under an equal key and before any document it was built from
// leaves the store, so it is always what a build would return now. Approvals
// are not cached: they are resolved on every call from live settings.
//
// Concurrent callers with the same key share one build. A build that read a
// view with entries listed before their backend changed is served but not
// cached; a build is stored under the stamps of what it read, which a change
// that landed meanwhile no longer matches.
type sessionCatalogue struct {
	mu      sync.Mutex
	entries map[string]*sessionCatalogueEntry
	flights map[sessionCatalogueFlightKey]*sessionCatalogueFlight
	// ended is when each session recently ended (forget): a build that
	// began before is not kept.
	ended map[string]time.Time
	now   func() time.Time
	ttl   time.Duration
	max   int
	// waiting is called when a caller has joined a build (joined) or
	// started one (tests).
	waiting func(joined bool)
}

// sessionCatalogueKey is everything but the registry a session's catalogue
// is built from.
type sessionCatalogueKey struct {
	subject    string
	visibility string
	caps       oauthstore.CapabilityStamp
	core       coreStamp
}

// sessionCatalogueEntry is one session's cached catalogue.
type sessionCatalogueEntry struct {
	key       sessionCatalogueKey
	registry  registryStamp
	tools     []mcp.Tool
	pass      *routingPass
	expiresAt time.Time
}

// sessionCatalogueFlightKey identifies a build callers may share.
type sessionCatalogueFlightKey struct {
	sessionID string
	key       sessionCatalogueKey
	registry  registryStamp
}

// sessionCatalogueFlight is a build in flight. ok is false when the build
// failed: its callers build the catalogue without the cache.
type sessionCatalogueFlight struct {
	done  chan struct{}
	tools []mcp.Tool
	ok    bool
}

// sessionCatalogueBuild is one build of a session's catalogue.
type sessionCatalogueBuild struct {
	tools    []mcp.Tool
	assembly sessionAssembly
	// caps is the stamp of the capability entries the build read.
	caps oauthstore.CapabilityStamp
	// docsExpireAt is when the first document the build read leaves the
	// store; zero when none does.
	docsExpireAt time.Time
	// cacheable is false when the build read no complete, current view.
	cacheable bool
	// failed is true when the build did not finish (it panicked).
	failed bool
}

func newSessionCatalogue() *sessionCatalogue {
	return &sessionCatalogue{
		entries: map[string]*sessionCatalogueEntry{},
		flights: map[sessionCatalogueFlightKey]*sessionCatalogueFlight{},
		ended:   map[string]time.Time{},
		now:     clock.Now,
		ttl:     sessionCatalogueTTL,
		max:     sessionCatalogueMaxEntries,
	}
}

// cachedSessionTools returns the session's catalogue before approvals from
// the cache, or built and cached, and false when the caller must build it
// without the cache: no cache, an organization principal, a store that cannot
// stamp a session, a failed read, a core catalogue being rebuilt, a failed
// shared build, or a request that ended while it waited.
func (a *AggregatorServer) cachedSessionTools(ctx context.Context, sessionID string, wait readyWait) ([]mcp.Tool, bool) {
	c := a.sessionCatalogue
	if c == nil {
		return nil, false
	}
	if _, isPrincipal := api.OrganizationPrincipalFromContext(ctx); isPrincipal {
		countCatalogueLookup(ctx, catalogueBypass)
		return nil, false
	}
	stamper, ok := a.capabilityStore.(oauthstore.CapabilityStamper)
	if !ok {
		countCatalogueLookup(ctx, catalogueBypass)
		return nil, false
	}
	// The first listing of the process, or the first after a definition
	// changed, waits for the core catalogue as a build would.
	a.coreTools()
	core, valid := a.core.stamp()
	if !valid {
		countCatalogueLookup(ctx, catalogueBypass)
		return nil, false
	}
	caps, err := stamper.Stamp(ctx, sessionID)
	if err != nil {
		logging.Warn("Aggregator", "Could not stamp the session's capabilities, building its catalogue: %v", err)
		countCatalogueLookup(ctx, catalogueBypass)
		return nil, false
	}
	view := api.CallerVisibility(ctx)
	key := sessionCatalogueKey{
		subject:    getUserSubjectFromContext(ctx),
		visibility: visibilityKey(view),
		caps:       caps,
		core:       core,
	}
	return c.get(ctx, a.registry, seesFunc(view), sessionID, key, func(buildCtx context.Context) sessionCatalogueBuild {
		return a.buildSessionCatalogue(buildCtx, stamper, sessionID, view, wait, c.now)
	})
}

// buildSessionCatalogue builds the session's catalogue before approvals, as
// ListToolsForContext does without the cache, from one stamped read of the
// session's entries. A build that re-listed entries wrote them itself: it
// reads the session's entries once more, so it assembles and is stamped with
// what the store holds after its own writes rather than being stale at once.
func (a *AggregatorServer) buildSessionCatalogue(ctx context.Context, stamper oauthstore.CapabilityStamper, sessionID string, view api.ServerVisibility, wait readyWait, now func() time.Time) sessionCatalogueBuild {
	readAt := now()
	read, err := stamper.GetAllStamped(ctx, sessionID)
	if err != nil {
		logging.Warn("Aggregator", "Could not read the session's capabilities from the store: %v", err)
	}
	if a.freshenSessionView(ctx, sessionID, read.Capabilities, wait) && err == nil {
		// An entry whose re-listing outlived the wait still predates its
		// server's change in this read: the assembly is not current and the
		// build is served, not cached.
		// A failed read serves the first one with the re-listed entries,
		// uncached.
		rereadAt := now()
		reread, rerr := stamper.GetAllStamped(ctx, sessionID)
		if rerr != nil {
			logging.Warn("Aggregator", "Could not read the session's capabilities from the store: %v", rerr)
			err = rerr
		} else {
			readAt, read = rereadAt, reread
			a.dropRefusedEntries(ctx, read.Capabilities)
		}
	}
	caps := read.Capabilities
	assembly := a.registry.AssembleSessionTools(caps, seesFunc(view))
	coreTools, workflowSteps := a.coreTools()
	tools := make([]mcp.Tool, 0, len(assembly.tools)+len(coreTools))
	tools = append(tools, assembly.tools...)
	tools = append(tools, coreTools...)
	deriveWorkflowReadOnlyHints(tools, workflowSteps)
	built := sessionCatalogueBuild{
		tools:     tools,
		assembly:  assembly,
		caps:      read.Stamp,
		cacheable: err == nil && assembly.current,
	}
	if read.ExpiresIn != oauthstore.NoDocumentExpiry {
		built.docsExpireAt = readAt.Add(read.ExpiresIn)
	}
	return built
}

// get serves the session's catalogue under key from the cache when the
// registry, over the servers sees admits, still has the entry's stamp,
// replaying the entry's routing writes, and otherwise joins or starts the
// build of it.
func (c *sessionCatalogue) get(ctx context.Context, registry *ServerRegistry, sees func(string) bool, sessionID string, key sessionCatalogueKey, build func(context.Context) sessionCatalogueBuild) ([]mcp.Tool, bool) {
	c.mu.Lock()
	entry := c.entries[sessionID]
	fresh := entry != nil && entry.key == key && c.now().Before(entry.expiresAt)
	c.mu.Unlock()
	if fresh && registry.ReplayIfStamped(entry.registry, entry.pass, sees) {
		countCatalogueLookup(ctx, catalogueHit)
		return append([]mcp.Tool(nil), entry.tools...), true
	}

	flightKey := sessionCatalogueFlightKey{sessionID: sessionID, key: key, registry: registry.CatalogueStamp(sees)}
	c.mu.Lock()
	flight, joined := c.flights[flightKey]
	if !joined {
		flight = &sessionCatalogueFlight{done: make(chan struct{})}
		c.flights[flightKey] = flight
		startedAt := c.now()
		buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCatalogueBuildTimeout)
		go func() {
			defer cancel()
			c.land(ctx, flightKey, flight, startedAt, safeBuild(buildCtx, sessionID, build))
		}()
	}
	c.mu.Unlock()
	if c.waiting != nil {
		c.waiting(joined)
	}

	select {
	case <-flight.done:
		if !flight.ok {
			return nil, false
		}
		return append([]mcp.Tool(nil), flight.tools...), true
	case <-ctx.Done():
		// The caller builds without the cache; with its request ended that
		// build ends at once too.
		return nil, false
	}
}

// safeBuild runs build, and reports a build that panicked as failed instead
// of taking the process down with it.
func safeBuild(ctx context.Context, sessionID string, build func(context.Context) sessionCatalogueBuild) (built sessionCatalogueBuild) {
	defer func() {
		if r := recover(); r != nil {
			logging.Error("Aggregator", nil, "Building the catalogue of session %s panicked: %v", logging.TruncateIdentifier(sessionID), r)
			built = sessionCatalogueBuild{failed: true}
		}
	}()
	return build(ctx)
}

// land ends a flight with its build, caching the build when it may be: it
// read a complete, current view, its documents stay in the store a while,
// and its session did not end while it ran.
func (c *sessionCatalogue) land(ctx context.Context, flightKey sessionCatalogueFlightKey, flight *sessionCatalogueFlight, startedAt time.Time, built sessionCatalogueBuild) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Whether the session ended since the build started is read while this
	// flight still keeps its end from being swept.
	endedAt, ended := c.ended[flightKey.sessionID]
	delete(c.flights, flightKey)
	flight.tools, flight.ok = built.tools, !built.failed
	defer close(flight.done)

	now := c.now()
	c.sweepLocked(now)
	if !built.cacheable || (ended && !endedAt.Before(startedAt)) {
		countCatalogueLookup(ctx, catalogueUncacheable)
		delete(c.entries, flightKey.sessionID)
		return
	}
	countCatalogueLookup(ctx, catalogueMiss)
	expiresAt := now.Add(c.ttl)
	if !built.docsExpireAt.IsZero() && built.docsExpireAt.Before(expiresAt) {
		expiresAt = built.docsExpireAt
	}
	key := flightKey.key
	key.caps = built.caps
	c.entries[flightKey.sessionID] = &sessionCatalogueEntry{
		key:       key,
		registry:  built.assembly.stamp,
		tools:     built.tools,
		pass:      built.assembly.pass,
		expiresAt: expiresAt,
	}
	for len(c.entries) > c.max {
		oldest := ""
		for sessionID, e := range c.entries {
			if oldest == "" || e.expiresAt.Before(c.entries[oldest].expiresAt) {
				oldest = sessionID
			}
		}
		delete(c.entries, oldest)
	}
}

// sweepLocked drops the entries past their expiry, and the ends of sessions
// with no build in flight: a build that started before its session ended,
// however long it runs, still finds the end when it lands. Caller holds c.mu.
func (c *sessionCatalogue) sweepLocked(now time.Time) {
	for sessionID, e := range c.entries {
		if !now.Before(e.expiresAt) {
			delete(c.entries, sessionID)
		}
	}
	building := map[string]bool{}
	for key := range c.flights {
		building[key.sessionID] = true
	}
	for sessionID := range c.ended {
		if !building[sessionID] {
			delete(c.ended, sessionID)
		}
	}
}

// forget drops a session's cached catalogue and keeps a build of it in
// flight from caching it again. Only a build in flight needs the end: one
// that starts later reads the session as it is then.
func (c *sessionCatalogue) forget(sessionID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, sessionID)
	for key := range c.flights {
		if key.sessionID == sessionID {
			c.ended[sessionID] = c.now()
			return
		}
	}
}
