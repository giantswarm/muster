package aggregator

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
)

// Each test below changes one input of a session's catalogue after the
// catalogue was cached and asserts the next listing shows the change, as a
// build would: the mechanism the test names is what makes it miss the cache.

func TestSessionCatalogue_ServesAnUnchangedCatalogueWithoutABuild(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")

	first := r.list("s1", "alice")
	assert.Equal(t, []string{"x_github_list_repos", "x_tools_ping"}, first)
	builds := r.builds()
	for range 3 {
		assert.Equal(t, first, r.list("s1", "alice"))
	}
	assert.Equal(t, builds, r.builds(), "no build while nothing changed")
}

// The session's capability entries (the store stamp): a sign-in, a
// sign-out or a re-listing on another replica writes the shared store.
func TestSessionCatalogue_ASignInOnAnotherReplicaShowsAtOnce(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	r.list("s1", "alice")

	r.signInOn(t, r.replica, "s1", "gitlab", "list_projects")
	assert.Equal(t, []string{"x_github_list_repos", "x_gitlab_list_projects", "x_tools_ping"}, r.list("s1", "alice"))
}

func TestSessionCatalogue_ASignOutOnAnotherReplicaHidesAtOnce(t *testing.T) {
	r := newCatalogueRig(t)
	ctx := context.Background()
	r.signIn(t, "s1", "github", "list_repos")
	r.signIn(t, "s1", "gitlab", "list_projects")
	r.list("s1", "alice")

	require.NoError(t, r.replica.DeleteEntry(ctx, "s1", "github"))
	assert.Equal(t, []string{"x_gitlab_list_projects", "x_tools_ping"}, r.list("s1", "alice"))

	require.NoError(t, r.replica.Delete(ctx, "s1"))
	assert.Equal(t, []string{"x_tools_ping"}, r.list("s1", "alice"), "the session ended: no entry left")
}

func TestSessionCatalogue_ARelistingOnAnotherReplicaShowsAtOnce(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	r.list("s1", "alice")

	r.signInOn(t, r.replica, "s1", "github", "list_repos", "create_repo")
	assert.Equal(t, []string{"x_github_create_repo", "x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"))
}

// A server's tools changing (tools/list_changed, a reconnect): the entry's
// tool list version.
func TestSessionCatalogue_AServersNewToolsShowAtOnce(t *testing.T) {
	r := newCatalogueRig(t)
	r.list("s1", "alice")

	info, ok := r.agg.registry.GetServerInfo("tools")
	require.True(t, ok)
	info.UpdateTools([]mcp.Tool{{Name: "pong"}})
	assert.Equal(t, []string{"x_tools_pong"}, r.list("s1", "alice"))
}

// Servers added and removed: the registry's entries and their serials.
func TestSessionCatalogue_AServerAddedOrRemovedShowsAtOnce(t *testing.T) {
	r := newCatalogueRig(t)
	r.list("s1", "alice")

	require.NoError(t, r.agg.registry.Register(context.Background(), ServerRegistration{Name: "docs"}, &mockMCPClient{tools: []mcp.Tool{{Name: "search"}}}))
	assert.Equal(t, []string{"x_docs_search", "x_tools_ping"}, r.list("s1", "alice"))

	require.NoError(t, r.agg.registry.Deregister("docs"))
	assert.Equal(t, []string{"x_tools_ping"}, r.list("s1", "alice"))
}

// A server whose MCPServer changed is registered again under its name:
// the new entry's serial.
func TestSessionCatalogue_AServerRegisteredAgainShowsAtOnce(t *testing.T) {
	r := newCatalogueRig(t)
	r.list("s1", "alice")

	require.NoError(t, r.agg.registry.Deregister("tools"))
	require.NoError(t, r.agg.registry.Register(context.Background(), ServerRegistration{Name: "tools"}, &mockMCPClient{tools: []mcp.Tool{{Name: "pong"}}}))
	assert.Equal(t, []string{"x_tools_pong"}, r.list("s1", "alice"))
}

// A server going down: its service state.
func TestSessionCatalogue_AServerDownHidesItsToolsAtOnce(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	r.states.states["github"] = api.StateConnected
	r.list("s1", "alice")

	r.states.states["github"] = api.StateFailed
	assert.Equal(t, []string{"x_tools_ping"}, r.list("s1", "alice"))
}

// A server's backend rolling: the time it was last seen to change. A build
// judges the session's entries against it (re-lists the ones that predate
// it), so the cached catalogue is not served.
func TestSessionCatalogue_ABackendRollBuildsAgain(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	r.list("s1", "alice")
	builds := r.builds()

	info, ok := r.agg.registry.GetServerInfo("github")
	require.True(t, ok)
	require.True(t, info.MarkRolled())
	r.list("s1", "alice")
	assert.Greater(t, r.builds(), builds)
}

// An assembly over an entry listed before its server's backend changed is
// not current: it is served, never cached.
func TestAssembleSessionTools_AnEntryPredatingARollIsNotCurrent(t *testing.T) {
	r := newCatalogueRig(t)
	info, ok := r.agg.registry.GetServerInfo("github")
	require.True(t, ok)
	listedAt := time.Now()
	caps := map[string]*oauthstore.Capabilities{"github": {Tools: []mcp.Tool{{Name: "list_repos"}}, ListedAt: listedAt}}
	assert.True(t, r.agg.registry.AssembleSessionTools(caps, nil).current)

	require.True(t, info.MarkRolled())
	caps["github"].ListedAt = info.RolledAt().Add(-time.Second)
	assert.False(t, r.agg.registry.AssembleSessionTools(caps, nil).current)
}

// A server's prefix: the registry's naming version.
func TestSessionCatalogue_AServersNewPrefixShowsAtOnce(t *testing.T) {
	r := newCatalogueRig(t)
	r.list("s1", "alice")

	r.agg.registry.SetServerPrefix("tools", "t")
	assert.Equal(t, []string{"x_t_ping"}, r.list("s1", "alice"))
}

// A workflow or core tool changing: the core catalogue's generation.
func TestSessionCatalogue_ACoreChangeBuildsAgain(t *testing.T) {
	r := newCatalogueRig(t)
	r.list("s1", "alice")
	builds := r.builds()

	r.agg.core.invalidate()
	r.list("s1", "alice")
	assert.Equal(t, builds+1, r.builds())
}

// The caller's visibility: per-user and organization RBAC on MCPServers.
func TestSessionCatalogue_AnotherVisibilityIsNotServedTheCatalogue(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	assert.Equal(t, []string{"x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"))

	useVisibility(t, api.ServersOfNamespacesVisible("muster", []string{"org-a"}))
	assert.Empty(t, r.list("s1", "alice"), "the caller sees no server of muster's namespace")
}

// The person: a session's catalogue is never served to another subject.
func TestSessionCatalogue_AnotherSubjectBuildsItsOwn(t *testing.T) {
	r := newCatalogueRig(t)
	r.list("s1", "alice")
	builds := r.builds()

	r.list("s1", "bob")
	assert.Equal(t, builds+1, r.builds())
}

// Two sessions keep their own catalogues, however their calls interleave.
func TestSessionCatalogue_SessionsNeverSeeEachOthersCatalogue(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	r.signIn(t, "s2", "gitlab", "list_projects")

	for range 3 {
		assert.Equal(t, []string{"x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"))
		assert.Equal(t, []string{"x_gitlab_list_projects", "x_tools_ping"}, r.list("s2", "bob"))
	}
}

// An organization principal's catalogue is never cached.
func TestSessionCatalogue_AnOrganizationPrincipalIsNotCached(t *testing.T) {
	r := newCatalogueRig(t)
	ctx := api.WithOrganizationPrincipal(sessionCtx("s1", "alice"), api.OrganizationPrincipal{Organization: "org-a", Namespace: "org-a"})

	_, cached := r.agg.cachedSessionTools(ctx, "s1", readyWait{})
	assert.False(t, cached)
}

// The TTL is the backstop for a change no input shows.
func TestSessionCatalogue_BuildsAgainPastItsTTL(t *testing.T) {
	r := newCatalogueRig(t)
	r.list("s1", "alice")
	builds := r.builds()

	*r.now = r.now.Add(r.agg.sessionCatalogue.ttl)
	r.list("s1", "alice")
	assert.Equal(t, builds+1, r.builds())
}

// The cache holds at most max sessions; the oldest goes first.
func TestSessionCatalogue_EvictsTheOldestSessionPastItsSize(t *testing.T) {
	r := newCatalogueRig(t)
	r.agg.sessionCatalogue.max = 2
	for _, session := range []string{"s1", "s2", "s3"} {
		r.list(session, "alice")
		*r.now = r.now.Add(1)
	}
	r.agg.sessionCatalogue.mu.Lock()
	_, kept := r.agg.sessionCatalogue.entries["s1"]
	size := len(r.agg.sessionCatalogue.entries)
	r.agg.sessionCatalogue.mu.Unlock()
	assert.False(t, kept)
	assert.Equal(t, 2, size)
}

// A session's end drops its catalogue.
func TestSessionCatalogue_ASessionsEndDropsItsCatalogue(t *testing.T) {
	r := newCatalogueRig(t)
	r.list("s1", "alice")

	r.agg.tearDownSession(context.Background(), "s1")
	r.agg.sessionCatalogue.mu.Lock()
	_, kept := r.agg.sessionCatalogue.entries["s1"]
	r.agg.sessionCatalogue.mu.Unlock()
	assert.False(t, kept)
}
