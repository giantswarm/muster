package aggregator

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// A build that re-lists a stale entry writes the session's entries itself:
// the catalogue it caches is stamped with what it served, so the next
// listing is a hit, not a build that undoes the last one.
func TestSessionCatalogue_ARelistingBuildKeepsItsOwnEntry(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	r.agg.connPool.Put("s1", "github", &notifMockClient{tools: []mcp.Tool{{Name: "list_repos"}, {Name: "list_prs"}}})
	r.list("s1", "alice")

	info, ok := r.agg.registry.GetServerInfo("github")
	require.True(t, ok)
	require.True(t, info.MarkRolled())
	assert.Equal(t, []string{"x_github_list_prs", "x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"))
	builds := r.builds()

	assert.Equal(t, []string{"x_github_list_prs", "x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"))
	assert.Equal(t, builds, r.builds(), "the re-listed catalogue is served from the cache")
}

// invisibleRig is the catalogue rig with a connected server of org-b, and a
// caller who sees only the servers of muster's namespace.
func invisibleRig(t *testing.T) *catalogueRig {
	t.Helper()
	r := newCatalogueRig(t)
	require.NoError(t, r.agg.registry.Register(context.Background(), ServerRegistration{Name: "org-b/other"}, &mockMCPClient{tools: []mcp.Tool{{Name: "echo"}}}))
	useVisibility(t, api.ServersOfNamespacesVisible("muster", []string{"muster"}))
	return r
}

// A change to a server the caller cannot see changes nothing the caller is
// listed: its cached catalogue is still served.
func TestSessionCatalogue_AChangeToAnUnseenServerKeepsTheCatalogue(t *testing.T) {
	r := invisibleRig(t)
	r.list("s1", "alice")
	builds := r.builds()

	other, ok := r.agg.registry.GetServerInfo("org-b/other")
	require.True(t, ok)
	other.UpdateTools([]mcp.Tool{{Name: "echo"}, {Name: "shout"}})
	require.NoError(t, r.agg.registry.Register(context.Background(), ServerRegistration{Name: "org-b/more"}, &mockMCPClient{tools: []mcp.Tool{{Name: "echo"}}}))
	r.agg.registry.SetServerPrefix("org-b/other", "o")

	assert.Equal(t, []string{"x_tools_ping"}, r.list("s1", "alice"))
	assert.Equal(t, builds, r.builds(), "no build for a change the caller cannot see")
}

// A change to a server the caller sees still builds again.
func TestSessionCatalogue_AChangeToASeenServerBuildsAgainUnderAView(t *testing.T) {
	r := invisibleRig(t)
	r.list("s1", "alice")

	tools, ok := r.agg.registry.GetServerInfo("tools")
	require.True(t, ok)
	tools.UpdateTools([]mcp.Tool{{Name: "ping"}, {Name: "pong"}})
	assert.Equal(t, []string{"x_tools_ping", "x_tools_pong"}, r.list("s1", "alice"))
}

// A caller who comes to see another namespace is listed its servers at once.
func TestSessionCatalogue_AWiderVisibilityShowsAtOnce(t *testing.T) {
	r := invisibleRig(t)
	assert.Equal(t, []string{"x_tools_ping"}, r.list("s1", "alice"))

	useVisibility(t, api.ServersOfNamespacesVisible("muster", []string{"muster", "org-b"}))
	assert.Equal(t, []string{"x_org-b_other_echo", "x_tools_ping"}, r.list("s1", "alice"))
}

// Sessions ending with no build of theirs in flight leave nothing behind.
func TestSessionCatalogue_EndedSessionsAreNotKept(t *testing.T) {
	r := newCatalogueRig(t)
	c := r.agg.sessionCatalogue
	for i := range 1000 {
		c.forget(fmt.Sprintf("s%d", i))
	}
	c.mu.Lock()
	ended := len(c.ended)
	c.mu.Unlock()
	assert.Zero(t, ended)
}

// A build whose read after its own re-listing fails serves what it read
// before, with the re-listed entries, and caches nothing.
func TestSessionCatalogue_AFailedReadAfterARelistingServesTheFirstRead(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	r.agg.connPool.Put("s1", "github", &notifMockClient{tools: []mcp.Tool{{Name: "list_repos"}, {Name: "list_prs"}}})
	info, ok := r.agg.registry.GetServerInfo("github")
	require.True(t, ok)
	require.True(t, info.MarkRolled())
	reads := 0
	r.store.beforeRead = func() {
		if reads++; reads == 2 {
			r.store.failRead = errors.New("valkey unavailable")
		}
	}

	assert.Equal(t, []string{"x_github_list_prs", "x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"))
	r.store.beforeRead, r.store.failRead = nil, nil
	builds := r.builds()
	r.list("s1", "alice")
	assert.Greater(t, r.builds(), builds, "the build was not cached")
}
