package aggregator

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// A burst of discovery calls of one session builds its catalogue once.
func TestSessionCatalogue_ABurstBuildsOnce(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	held, release := r.store.holdBuilds(t)
	var arrived atomic.Int32
	r.agg.sessionCatalogue.waiting = func(bool) { arrived.Add(1) }

	const burst = 10
	results := make([][]string, burst)
	var wg sync.WaitGroup
	for i := range burst {
		wg.Go(func() { results[i] = r.list("s1", "alice") })
	}
	<-held
	// Every caller has joined or started a build before the one held is
	// let go, so none can find its answer cached.
	require.Eventually(t, func() bool { return arrived.Load() == burst }, 5*time.Second, time.Millisecond)
	release()
	wg.Wait()

	assert.Equal(t, 1, r.builds())
	for i := range burst {
		assert.Equal(t, []string{"x_github_list_repos", "x_tools_ping"}, results[i])
	}
}

// A capability write that lands while a build runs, after the build read
// the store, is not hidden by it: the build is kept under the stamp read
// before it started, which the next call no longer matches.
func TestSessionCatalogue_AWriteDuringABuildIsNotHidden(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	held, release := r.store.holdBuilds(t)

	done := make(chan []string)
	go func() { done <- r.list("s1", "alice") }()
	<-held
	r.signIn(t, "s1", "gitlab", "list_projects")
	release()
	assert.Equal(t, []string{"x_github_list_repos", "x_tools_ping"}, <-done, "the build read the store before the sign-in")

	assert.Equal(t, []string{"x_github_list_repos", "x_gitlab_list_projects", "x_tools_ping"}, r.list("s1", "alice"))
}

// A caller that comes after a registry change does not join a build that
// began before it: it would be answered without the change.
func TestSessionCatalogue_ACallerAfterARegistryChangeDoesNotJoinAnOlderBuild(t *testing.T) {
	r := newCatalogueRig(t)
	held, release := r.store.holdBuilds(t)
	joins := make(chan bool, 2)
	r.agg.sessionCatalogue.waiting = func(joined bool) { joins <- joined }

	first := make(chan []string)
	go func() { first <- r.list("s1", "alice") }()
	<-held
	require.False(t, <-joins)

	info, ok := r.agg.registry.GetServerInfo("tools")
	require.True(t, ok)
	info.UpdateTools([]mcp.Tool{{Name: "pong"}})
	second := make(chan []string)
	go func() { second <- r.list("s1", "alice") }()
	if <-joins {
		release()
		t.Fatal("the caller after the change joined the build that began before it")
	}
	<-held
	release()
	<-first
	assert.Equal(t, []string{"x_tools_pong"}, <-second)
}

// A listing served from the cache writes the routing tables as its build
// did: another session's listing may have withdrawn a family tool this
// session's server offers, and a call routes through the tables.
func TestSessionCatalogue_AServedListingRestoresItsRouting(t *testing.T) {
	r := newCatalogueRig(t)
	require.NoError(t, r.agg.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "k8s-a", Family: &api.MCPServerFamily{Name: "kubernetes", InstanceArg: "cluster"}},
		URL:                "https://k8s-a.example",
		AuthConfig:         &api.MCPServerAuth{ForwardToken: true},
	}))
	r.signIn(t, "s1", "k8s-a", "list_pods", "pause_cluster")
	r.signIn(t, "s2", "k8s-a", "list_pods")

	assert.Contains(t, r.list("s1", "alice"), "x_kubernetes_pause_cluster")
	r.list("s2", "bob")
	require.Empty(t, r.agg.registry.GetToolServerNames("x_kubernetes_pause_cluster"), "s2's listing withdrew it")

	builds := r.builds()
	r.list("s1", "alice")
	assert.Equal(t, builds, r.builds(), "served from the cache")
	assert.Equal(t, []string{"k8s-a"}, r.agg.registry.GetToolServerNames("x_kubernetes_pause_cluster"))
}

// Sessions listing in parallel while their servers change keep their own
// catalogues (run with -race).
func TestSessionCatalogue_ParallelSessionsWhileServersChange(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	r.signIn(t, "s2", "gitlab", "list_projects")
	info, ok := r.agg.registry.GetServerInfo("tools")
	require.True(t, ok)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				assert.Contains(t, r.list("s1", "alice"), "x_github_list_repos")
				assert.NotContains(t, r.list("s1", "alice"), "x_gitlab_list_projects")
			}
		})
		wg.Go(func() {
			for range 20 {
				assert.Contains(t, r.list("s2", "bob"), "x_gitlab_list_projects")
				assert.NotContains(t, r.list("s2", "bob"), "x_github_list_repos")
			}
		})
	}
	wg.Go(func() {
		for i := range 20 {
			info.UpdateTools([]mcp.Tool{{Name: "ping"}, {Name: "pong" + string(rune('a'+i))}})
		}
	})
	wg.Wait()
	info.UpdateTools([]mcp.Tool{{Name: "ping"}})
	assert.Equal(t, []string{"x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"))
}
