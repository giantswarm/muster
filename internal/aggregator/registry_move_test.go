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

// A server moves from muster's namespace to a platform namespace while muster
// runs: the old slack is removed, then public-agents/slack registers under the
// same exposed names. A session that listed the old server's tool and
// resource before the move is routed to the replacement only: a read of the
// shared resource reaches it without an ambiguity error, and a call to the
// OAuth tool answers the replacement's sign-in challenge rather than failing
// on the removed server.
func TestServerMove_RoutesToTheReplacementOnly(t *testing.T) {
	api.RegisterPlatformNamespaces([]string{"public-agents"})
	t.Cleanup(func() { api.RegisterPlatformNamespaces(nil) })
	handler := &challengeCountingOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(handler)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })

	ctx := context.Background()
	a := newTestAggregatorWithPool(t)
	pinned := &api.MCPServerAuth{Type: "oauth", AuthorizationServer: &api.MCPServerAuthAuthorizationServer{Issuer: answerIssuer, Scopes: "repo"}}
	caps := &oauthstore.Capabilities{
		Tools:     []mcp.Tool{{Name: "post"}},
		Resources: []mcp.Resource{{URI: "notes", Name: "notes"}},
	}

	// Before the move: session-1 is signed in to slack and lists its tool
	// and resource.
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "slack"},
		URL:                "https://slack.example.com/mcp",
		AuthInfo:           &AuthInfo{Issuer: answerIssuer, Scope: "repo"},
		AuthConfig:         pinned,
	}))
	require.NoError(t, a.authStore.MarkAuthenticated(ctx, "session-1", "slack"))
	require.NoError(t, a.capabilityStore.Set(ctx, "session-1", "slack", caps))
	tools := a.registry.GetAllToolsForSession(ctx, a.capabilityStore, "session-1")
	require.Len(t, tools, 1)
	require.Equal(t, "x_slack_post", tools[0].Name)
	resources := a.registry.GetAllResourcesForSession(ctx, a.capabilityStore, "session-1")
	require.Len(t, resources, 1)
	require.Equal(t, "x_slack_notes", resources[0].Resource.URI)

	// The move: the old server is removed, then its replacement registers.
	require.NoError(t, a.DeregisterServer("slack"))
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "public-agents/slack", Namespace: "public-agents"},
		URL:                "https://slack.public-agents.example.com/mcp",
		AuthInfo:           &AuthInfo{Issuer: answerIssuer, Scope: "repo"},
		AuthConfig:         pinned,
	}))

	// session-2 is signed in to the replacement and lists its resources.
	require.NoError(t, a.authStore.MarkAuthenticated(ctx, "session-2", "public-agents/slack"))
	require.NoError(t, a.capabilityStore.Set(ctx, "session-2", "public-agents/slack", caps))
	replacement := &readMockClient{}
	a.connPool.Put("session-2", "public-agents/slack", replacement)
	a.registry.GetAllResourcesForSession(ctx, a.capabilityStore, "session-2")
	a.registry.GetAllResourcesForSession(ctx, a.capabilityStore, "session-2")

	server, original, err := a.registry.ResolveResourceName("x_slack_notes")
	require.NoError(t, err, "the removed server no longer provides the URI")
	assert.Equal(t, "public-agents/slack", server)
	assert.Equal(t, "notes", original)
	assert.Equal(t, []string{"public-agents/slack"}, a.registry.GetResourceServerNames("x_slack_notes"))

	_, err = a.ReadResource(api.WithSubject(api.WithSessionID(ctx, "session-2"), answerSubject), "x_slack_notes", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"notes"}, replacement.readURIs, "read through the replacement")

	// session-1 listed x_slack_post before the move and is not signed in to
	// the replacement: its call answers the replacement's sign-in.
	result, err := a.CallToolInternal(api.WithSubject(api.WithSessionID(ctx, "session-1"), answerSubject), "x_slack_post", map[string]any{})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.IsError)
	assert.Contains(t, mcpText(result), "auth_required: server 'public-agents/slack'")
	assert.Contains(t, mcpText(result), "https://muster.example.com/oauth/proxy/start")
	assert.Equal(t, 1, handler.challenges)
}

// registerListedServer registers a shared server offering one tool, one
// resource and one prompt, and lists them so their routing entries are
// recorded.
func registerListedServer(t *testing.T, registry *ServerRegistry, name string) {
	t.Helper()
	client := &mockMCPClient{
		tools:     []mcp.Tool{{Name: "op"}},
		resources: []mcp.Resource{{URI: "doc", Name: "doc"}},
		prompts:   []mcp.Prompt{{Name: "brief"}},
	}
	require.NoError(t, registry.Register(context.Background(), ServerRegistration{Name: name}, client))
	registry.GetAllTools()
	registry.GetAllResources()
	registry.GetAllPrompts()
}

// routesOf reports which of name's tool, resource and prompt names still
// resolve, as "tool", "resource" and "prompt".
func routesOf(registry *ServerRegistry, name string) []string {
	var routes []string
	prefix := "x_" + name + "_"
	if server, _, err := registry.ResolveToolName(prefix + "op"); err == nil && server == name {
		routes = append(routes, "tool")
	}
	if server, _, err := registry.ResolveResourceName(prefix + "doc"); err == nil && server == name {
		routes = append(routes, "resource")
	}
	if server, _, err := registry.ResolvePromptName(prefix + "brief"); err == nil && server == name {
		routes = append(routes, "prompt")
	}
	return routes
}

// A server whose connection is lost is deregistered with its routes kept, so
// a call in the reconnect window waits for it. When the server is then
// removed for good, its entry is already gone; the removal still clears its
// routes.
func TestServerRemoval_ClearsRoutesOfAnEntryAlreadyGone(t *testing.T) {
	a := newTestAggregatorWithPool(t)
	registerListedServer(t, a.registry, "gone")
	require.Equal(t, []string{"tool", "resource", "prompt"}, routesOf(a.registry, "gone"))

	removed, err := a.DeregisterServerOnStateChange("gone", true)
	require.NoError(t, err)
	require.True(t, removed)
	_, registered := a.registry.GetServerInfo("gone")
	require.False(t, registered)
	assert.Equal(t, []string{"tool", "resource", "prompt"}, routesOf(a.registry, "gone"), "a reconnecting server keeps its routes")

	_ = a.DeregisterServer("gone")

	assert.Empty(t, routesOf(a.registry, "gone"))
	assert.Nil(t, a.registry.GetResourceServerNames("x_gone_doc"))
}

// A server whose definition is deleted loses its routes; other servers keep
// theirs.
func TestServerRemoval_ClearsRoutes(t *testing.T) {
	a := newTestAggregatorWithPool(t)
	registerListedServer(t, a.registry, "gone")
	registerListedServer(t, a.registry, "kept")

	require.NoError(t, a.DeregisterServer("gone"))

	assert.Empty(t, routesOf(a.registry, "gone"))
	assert.Equal(t, []string{"tool", "resource", "prompt"}, routesOf(a.registry, "kept"), "other servers keep theirs")
}

// Two servers expose the same scheme-bearing URI. Removing one leaves the
// other as the URI's only provider, without another listing.
func TestServerRemoval_SharedURIKeepsTheOtherProvider(t *testing.T) {
	a := newTestAggregatorWithPool(t)
	for _, name := range []string{"gone", "kept"} {
		client := &mockMCPClient{resources: []mcp.Resource{{URI: "board://schema", Name: "schema"}}}
		require.NoError(t, a.registry.Register(context.Background(), ServerRegistration{Name: name}, client))
	}
	a.registry.GetAllResources()
	require.Equal(t, []string{"gone", "kept"}, a.registry.GetResourceServerNames("board://schema"))

	require.NoError(t, a.DeregisterServer("gone"))

	server, original, err := a.registry.ResolveResourceName("board://schema")
	require.NoError(t, err)
	assert.Equal(t, "kept", server)
	assert.Equal(t, "board://schema", original)
}

// A lookup that read a server's entry before the server was removed, and
// records the route only afterwards, records nothing: the replacement
// registered under the same exposed names keeps the route.
func TestServerRemoval_StaleLookupRecordsNoRoute(t *testing.T) {
	api.RegisterPlatformNamespaces([]string{"public-agents"})
	t.Cleanup(func() { api.RegisterPlatformNamespaces(nil) })
	a := newTestAggregatorWithPool(t)
	tools := func() *mockMCPClient { return &mockMCPClient{tools: []mcp.Tool{{Name: "op"}}} }
	require.NoError(t, a.registry.Register(context.Background(), ServerRegistration{Name: "slack"}, tools()))
	a.registry.GetAllTools()

	// The lookup reads the entry, then the server moves.
	stale, ok := a.registry.GetServerInfo("slack")
	require.True(t, ok)
	require.NoError(t, a.DeregisterServer("slack"))
	require.NoError(t, a.registry.Register(context.Background(), ServerRegistration{Name: "public-agents/slack", Namespace: "public-agents"}, tools()))
	a.registry.GetAllTools()

	// The lookup resumes.
	exposed, recorded := a.registry.ExposedToolNameOf("slack", stale, "op")
	assert.Equal(t, "x_slack_op", exposed)
	assert.False(t, recorded)

	server, original, err := a.registry.ResolveToolName("x_slack_op")
	require.NoError(t, err)
	assert.Equal(t, "public-agents/slack", server)
	assert.Equal(t, "op", original)
	_, err = a.CallToolInternal(context.Background(), "x_slack_op", map[string]any{})
	require.NoError(t, err, "the replacement handles the call")
}

// pausingCapabilityStore runs paused once, after GetAll has read the
// session's capabilities and before it returns them.
type pausingCapabilityStore struct {
	oauthstore.CapabilityStore
	paused func()
}

func (s *pausingCapabilityStore) GetAll(ctx context.Context, sessionID string) (map[string]*oauthstore.Capabilities, error) {
	caps, err := s.CapabilityStore.GetAll(ctx, sessionID)
	if paused := s.paused; paused != nil {
		s.paused = nil
		paused()
	}
	return caps, err
}

// A session's tool lookup reads the old entry's capabilities; while it reads
// them, the OAuth server is removed and registered again under the same key
// without the tool. The lookup records no route for the withdrawn tool.
func TestServerRemoval_LookupDuringCapabilityReadRecordsNoRoute(t *testing.T) {
	ctx := context.Background()
	a := newTestAggregatorWithPool(t)
	register := func() {
		require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
			ServerRegistration: ServerRegistration{Name: "slack"},
			URL:                "https://slack.example.com/mcp",
		}))
	}
	register()
	require.NoError(t, a.capabilityStore.Set(ctx, "session-1", "slack", &oauthstore.Capabilities{Tools: []mcp.Tool{{Name: "withdrawn"}}}))
	a.capabilityStore = &pausingCapabilityStore{CapabilityStore: a.capabilityStore, paused: func() {
		require.NoError(t, a.DeregisterServer("slack"))
		register()
	}}

	_, _, err := a.resolveUserTool("session-1", "x_slack_withdrawn")

	require.Error(t, err)
	_, _, err = a.registry.ResolveToolName("x_slack_withdrawn")
	require.Error(t, err, "the withdrawn tool stays unresolved")
}

// The same holds when the replacement registers under the same key: a lookup
// that read the old entry records nothing against the new one, so a tool the
// new registration no longer offers stays unresolved.
func TestServerRemoval_StaleLookupRecordsNothingForANewEntryUnderTheSameKey(t *testing.T) {
	a := newTestAggregatorWithPool(t)
	require.NoError(t, a.registry.Register(context.Background(), ServerRegistration{Name: "slack"}, &mockMCPClient{tools: []mcp.Tool{{Name: "withdrawn"}}}))
	a.registry.GetAllTools()

	stale, ok := a.registry.GetServerInfo("slack")
	require.True(t, ok)
	require.NoError(t, a.DeregisterServer("slack"))
	require.NoError(t, a.registry.Register(context.Background(), ServerRegistration{Name: "slack"}, &mockMCPClient{tools: []mcp.Tool{{Name: "op"}}}))
	a.registry.GetAllTools()

	_, recorded := a.registry.ExposedToolNameOf("slack", stale, "withdrawn")
	assert.False(t, recorded)

	_, _, err := a.registry.ResolveToolName("x_slack_withdrawn")
	require.Error(t, err, "the withdrawn tool stays unresolved")
	server, original, err := a.registry.ResolveToolName("x_slack_op")
	require.NoError(t, err)
	assert.Equal(t, "slack", server)
	assert.Equal(t, "op", original)
}

// A deregistration the registry skips -- the entry was registered again
// after the request, or it awaits per-session authentication and is kept --
// leaves the server's routes in place.
func TestServerRegistry_SkippedDeregistrationKeepsRoutes(t *testing.T) {
	t.Run("re-registered after the request", func(t *testing.T) {
		registry := NewServerRegistry("x")
		registerListedServer(t, registry, "svc")
		info, ok := registry.GetServerInfo("svc")
		require.True(t, ok)
		requestedAt := info.RegisteredAt.Add(-time.Nanosecond)

		// Both the removal for good, which clears routes, and the plain
		// deregistration skip an entry registered after the request.
		require.NoError(t, registry.RemoveRequestedAt("svc", requestedAt))
		require.NoError(t, registry.DeregisterRequestedAt("svc", requestedAt))

		current, registered := registry.GetServerInfo("svc")
		require.True(t, registered)
		assert.Same(t, info, current)
		assert.Equal(t, []string{"tool", "resource", "prompt"}, routesOf(registry, "svc"))
	})

	t.Run("kept for per-session authentication", func(t *testing.T) {
		registry := NewServerRegistry("x")
		require.NoError(t, registry.RegisterPendingAuth(PendingAuthRegistration{
			ServerRegistration: ServerRegistration{Name: "svc"},
			URL:                "https://svc.example.com/mcp",
		}))
		registry.ExposedToolName("svc", "op")
		registry.ExposedResourceURI("svc", "doc")
		registry.ExposedPromptName("svc", "brief")

		removed, err := registry.DeregisterUnlessSessionAuth("svc", time.Now().Add(time.Second))
		require.NoError(t, err)
		require.False(t, removed)

		assert.Equal(t, []string{"tool", "resource", "prompt"}, routesOf(registry, "svc"))
	})
}

// A call to a tool of a removed server that has no replacement fails with an
// error naming the tool.
func TestServerRemoval_CallToARemovedServersToolFails(t *testing.T) {
	a := newTestAggregatorWithPool(t)
	registerListedServer(t, a.registry, "gone")
	require.NoError(t, a.DeregisterServer("gone"))

	var err error
	assert.NotPanics(t, func() {
		_, err = a.CallToolInternal(context.Background(), "x_gone_op", map[string]any{})
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "x_gone_op")
}
