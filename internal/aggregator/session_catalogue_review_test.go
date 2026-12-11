package aggregator

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// A sign-in that lands between a call's stamp and its build's read, and is
// undone before the next call, leaves the store as stamped: the build is
// kept under the stamp of what it read, so the next call does not serve the
// server signed out of.
func TestSessionCatalogue_AnUndoneWriteDuringABuildIsNotServed(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	var once sync.Once
	r.store.beforeRead = func() {
		once.Do(func() { r.signInOn(t, r.replica, "s1", "gitlab", "list_projects") })
	}
	assert.Equal(t, []string{"x_github_list_repos", "x_gitlab_list_projects", "x_tools_ping"}, r.list("s1", "alice"))

	require.NoError(t, r.replica.DeleteEntry(context.Background(), "s1", "gitlab"))
	assert.Equal(t, []string{"x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"))
}

// A caller whose request ends while it waits for a build is not answered an
// empty catalogue as if it were the session's: it builds without the cache.
func TestSessionCatalogue_ACallerThatLeavesFallsThroughToABuild(t *testing.T) {
	r := newCatalogueRig(t)
	// The second caller joins the held build, and its request ends there.
	ctx, cancel := context.WithCancel(sessionCtx("s1", "alice"))
	defer cancel()
	r.agg.sessionCatalogue.waiting = func(joined bool) {
		if joined {
			cancel()
		}
	}
	held, release := r.store.holdBuilds(t)

	leader := make(chan []string)
	go func() { leader <- r.list("s1", "alice") }()
	<-held

	tools, cached := r.agg.cachedSessionTools(ctx, "s1", readyWait{})
	assert.False(t, cached, "falls through")
	assert.Nil(t, tools)

	release()
	<-leader
}

// A build whose read failed is served and not kept.
func TestSessionCatalogue_ABuildWithAFailedReadIsNotCached(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	r.store.failRead = errors.New("valkey away")
	r.list("s1", "alice")
	r.list("s1", "alice")
	assert.Equal(t, 2, r.builds(), "nothing kept from a failed read")

	r.store.failRead = nil
	assert.Equal(t, []string{"x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"))
}

// A build over an entry that predates its backend's roll, whose re-listing
// the request did not wait for, is served and not kept.
func TestSessionCatalogue_AStaleRollViewIsNotCached(t *testing.T) {
	r := newCatalogueRig(t)
	r.agg.config.ServerReadyWait = time.Nanosecond
	r.signIn(t, "s1", "github", "list_repos")
	relist := &blockingListClient{mockMCPClient: mockMCPClient{tools: []mcp.Tool{{Name: "list_repos"}}}, release: make(chan struct{})}
	t.Cleanup(func() { close(relist.release) })
	r.agg.connPool.Put("s1", "github", relist)
	info, ok := r.agg.registry.GetServerInfo("github")
	require.True(t, ok)
	require.True(t, info.MarkRolled())

	r.list("s1", "alice")
	builds := r.builds()
	r.list("s1", "alice")
	assert.Greater(t, r.builds(), builds, "the stale view was not kept")
}

// blockingListClient holds every tools listing until released.
type blockingListClient struct {
	mockMCPClient
	release chan struct{}
}

func (c *blockingListClient) ListTools(ctx context.Context) ([]mcp.Tool, error) {
	select {
	case <-c.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return c.mockMCPClient.ListTools(ctx)
}

// A build that panics fails its callers over to an uncached build instead
// of taking the process down.
func TestSessionCatalogue_APanickingBuildFailsOver(t *testing.T) {
	r := newCatalogueRig(t)
	c := r.agg.sessionCatalogue
	tools, cached := c.get(context.Background(), r.agg.registry, nil, "s1", sessionCatalogueKey{}, func(context.Context) sessionCatalogueBuild {
		panic("assembly bug")
	})
	assert.False(t, cached)
	assert.Nil(t, tools)
	c.mu.Lock()
	defer c.mu.Unlock()
	assert.Empty(t, c.entries)
	assert.Empty(t, c.flights)
}

// An entry is not served past the expiry of a document it was built from,
// and a build that read an entry whose document is already gone is not kept.
func TestSessionCatalogue_DoesNotOutliveItsDocuments(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	var blob string
	for _, key := range r.valkey.Keys() {
		if strings.Contains(key, "capblob:") {
			blob = key
		}
	}
	require.NotEmpty(t, blob)
	r.valkey.SetTTL(blob, 5*time.Second)

	r.list("s1", "alice")
	builds := r.builds()
	*r.now = r.now.Add(4 * time.Second)
	r.list("s1", "alice")
	assert.Equal(t, builds, r.builds(), "within the document's TTL")
	*r.now = r.now.Add(time.Second)
	r.list("s1", "alice")
	assert.Equal(t, builds+1, r.builds(), "at the document's expiry")

	// The document leaves the store while the session's hash, kept alive,
	// still names it: the server's tools are not served, and the session is
	// cached without them.
	r.valkey.Del(blob)
	*r.now = r.now.Add(5 * time.Second)
	assert.Equal(t, []string{"x_tools_ping"}, r.list("s1", "alice"))
	assert.Equal(t, []string{"x_tools_ping"}, r.list("s1", "alice"))
	assert.Equal(t, builds+2, r.builds(), "cached without the gone document")
}

// versionedServices answers a state and its count of changes per service.
type versionedServices struct {
	mu       sync.Mutex
	states   map[string]api.ServiceState
	versions map[string]uint64
}

type versionedService struct {
	stubServiceInfo
	version uint64
}

func (s versionedService) StateVersion() (uint64, bool) { return s.version, true }

func (v *versionedServices) set(name string, state api.ServiceState) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.states[name] = state
	v.versions[name]++
}

func (v *versionedServices) GetAll() []api.ServiceInfo                   { return nil }
func (v *versionedServices) GetByType(api.ServiceType) []api.ServiceInfo { return nil }
func (v *versionedServices) Get(name string) (api.ServiceInfo, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	state, ok := v.states[name]
	if !ok {
		return nil, false
	}
	return versionedService{stubServiceInfo: stubServiceInfo{name: name, state: state}, version: v.versions[name]}, true
}

// A server that went down and came back between two calls is judged again:
// the stamp counts its state changes, not only its state.
func TestSessionCatalogue_AServerThatWentDownAndBackBuildsAgain(t *testing.T) {
	r := newCatalogueRig(t)
	services := &versionedServices{states: map[string]api.ServiceState{}, versions: map[string]uint64{}}
	services.set("github", api.StateConnected)
	api.RegisterServiceRegistry(services)
	r.signIn(t, "s1", "github", "list_repos")
	r.list("s1", "alice")
	builds := r.builds()

	services.set("github", api.StateFailed)
	services.set("github", api.StateConnected)
	r.list("s1", "alice")
	assert.Equal(t, builds+1, r.builds())
}

// A build that lands after its session ended does not cache the session
// again.
func TestSessionCatalogue_ABuildLandingAfterTheSessionEndedIsNotKept(t *testing.T) {
	r := newCatalogueRig(t)
	held, release := r.store.holdBuilds(t)
	done := make(chan []string)
	go func() { done <- r.list("s1", "alice") }()
	<-held
	r.agg.sessionCatalogue.forget("s1")
	release()
	<-done

	c := r.agg.sessionCatalogue
	c.mu.Lock()
	_, kept := c.entries["s1"]
	c.mu.Unlock()
	assert.False(t, kept)
}

// Expired entries go when a build lands, however few sessions are cached.
func TestSessionCatalogue_SweepsExpiredEntries(t *testing.T) {
	r := newCatalogueRig(t)
	r.list("s1", "alice")
	*r.now = r.now.Add(r.agg.sessionCatalogue.ttl)
	r.list("s2", "bob")

	c := r.agg.sessionCatalogue
	c.mu.Lock()
	_, kept := c.entries["s1"]
	c.mu.Unlock()
	assert.False(t, kept)
}

// A build that outlives the build timeout, of a session that ended while it
// ran, is not kept, though builds of other sessions landed meanwhile.
func TestSessionCatalogue_ALongBuildOfAnEndedSessionIsNotKept(t *testing.T) {
	r := newCatalogueRig(t)
	held, release := r.store.holdBuilds(t)
	done := make(chan []string)
	go func() { done <- r.list("s1", "alice") }()
	<-held
	r.agg.sessionCatalogue.forget("s1")
	*r.now = r.now.Add(2 * sessionCatalogueBuildTimeout)

	// Another session's build lands first, and sweeps; s1's is still held
	// (it read s.hold before the test was told so).
	r.store.hold = nil
	r.list("s2", "bob")
	release()
	<-done

	c := r.agg.sessionCatalogue
	c.mu.Lock()
	_, kept := c.entries["s1"]
	_, otherKept := c.entries["s2"]
	c.mu.Unlock()
	assert.False(t, kept, "the ended session")
	assert.True(t, otherKept)
}
