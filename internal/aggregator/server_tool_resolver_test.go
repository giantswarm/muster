package aggregator

import (
	"context"
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
)

func TestResolveServerTool(t *testing.T) {
	a := bareAggregator()
	a.config.MusterNamespace = "muster"
	tools := []mcp.Tool{
		mcp.NewTool("check", mcp.WithReadOnlyHintAnnotation(true)),
		mcp.NewTool("start", mcp.WithReadOnlyHintAnnotation(false), mcp.WithDestructiveHintAnnotation(false), mcp.WithIdempotentHintAnnotation(true)),
		{Name: "unannotated"},
	}
	require.NoError(t, a.registry.Register(t.Context(), ServerRegistration{Name: "fixture"}, &mockMCPClient{tools: tools}))
	require.NoError(t, a.registry.Register(t.Context(), ServerRegistration{Name: "org-a/fixture", Namespace: "org-a"}, &mockMCPClient{tools: tools}))
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{ServerRegistration: ServerRegistration{Name: "signed-out"}}))
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "org-a/notes", Namespace: "org-a"},
		AuthConfig:         &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth},
	}))

	got, ok := a.ResolveServerTool("", "fixture", "check")
	require.True(t, ok)
	assert.Equal(t, "x_fixture_check", got.Exposed)
	assert.True(t, got.ReadOnly)

	got, ok = a.ResolveServerTool("muster", "fixture", "check")
	require.True(t, ok)
	assert.Equal(t, "x_fixture_check", got.Exposed)
	assert.True(t, got.ReadOnly)
	assert.True(t, got.IsDestructive())
	assert.False(t, got.IsIdempotent())

	server, original, err := a.registry.ResolveToolName(got.Exposed)
	require.NoError(t, err, "the exposed name routes back to the server's tool")
	assert.Equal(t, "fixture", server)
	assert.Equal(t, "check", original)

	got, ok = a.ResolveServerTool("", "fixture", "start")
	require.True(t, ok)
	assert.False(t, got.ReadOnly, "readOnlyHint false is not read-only")
	assert.False(t, got.IsDestructive(), "explicit destructiveHint false is preserved")
	assert.True(t, got.IsIdempotent(), "explicit idempotentHint true is preserved")

	got, ok = a.ResolveServerTool("", "fixture", "unannotated")
	require.True(t, ok)
	assert.False(t, got.ReadOnly, "a tool without the hint is not read-only")
	assert.Nil(t, got.DestructiveHint)
	assert.Nil(t, got.IdempotentHint)
	assert.True(t, got.IsDestructive(), "unannotated tool defaults to destructive")
	assert.False(t, got.IsIdempotent(), "unannotated tool defaults to non-idempotent")

	got, ok = a.ResolveServerTool("org-a", "fixture", "check")
	require.True(t, ok)
	assert.Equal(t, "x_org-a_fixture_check", got.Exposed)
	assert.True(t, got.ReadOnly)
	server, original, err = a.registry.ResolveToolName(got.Exposed)
	require.NoError(t, err, "the organization exposed name routes back to org-a/fixture")
	assert.Equal(t, "org-a/fixture", server)
	assert.Equal(t, "check", original)

	// A server an organization names muster is not muster's own.
	require.NoError(t, a.registry.Register(t.Context(), ServerRegistration{Name: "org-a/muster", Namespace: "org-a"}, &mockMCPClient{tools: tools}))
	got, ok = a.ResolveServerTool("org-a", "muster", "check")
	require.True(t, ok)
	assert.False(t, got.Builtin, "only muster's own tools are built in")

	// A session-auth server returns ok=false with SessionAuth=true and its
	// previewed exposed name without mutating the registry's reverse mapping.
	signedOut, ok := a.ResolveServerTool("org-a", "notes", "add_note")
	assert.False(t, ok)
	assert.Equal(t, api.ServerTool{Exposed: "x_org-a_notes_add_note", SessionAuth: true}, signedOut)
	_, _, err = a.registry.ResolveToolName(signedOut.Exposed)
	assert.Error(t, err, "previewing a session-auth tool must not register a reverse mapping")

	// Calling that exposed name as org-a's principal reaches CallToolInternal's
	// needs-person refusal directly.
	orgAPrincipal := api.OrganizationPrincipal{
		Organization:    "org-a",
		Namespace:       "org-a",
		ClientID:        "org-a-principal",
		Issuer:          "https://dex.example.com",
		Toolset:         []string{"server:org-a/fixture"},
		MusterNamespace: "muster",
	}
	useGate(t, &recordingGate{refuse: map[string]bool{}})
	ctx := api.WithOrganizationPrincipal(api.WithSubject(t.Context(), orgAPrincipal.Subject()), orgAPrincipal)
	_, err = a.CallToolInternal(ctx, signedOut.Exposed, nil)
	requireRefusal(t, err, signedOut.Exposed, api.OrganizationPrincipalCallNeedsPerson, "needs a person's sign-in")

	for name, ref := range map[string][3]string{
		"unknown tool":           {"", "fixture", "missing"},
		"unknown server":         {"", "other", "check"},
		"slash in server":        {"", "org-a/fixture", "check"},
		"cross-org slash":        {"org-b", "org-a/fixture", "check"},
		"other org namespace":    {"org-b", "fixture", "check"},
		"no server":              {"", "", "check"},
		"no tool":                {"", "fixture", ""},
		"a session's sign-in":    {"", "signed-out", "check"},
		"org session sign-in":    {"org-a", "notes", "add_note"},
		"muster server from org": {"org-b", "signed-out", "check"},
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := a.ResolveServerTool(ref[0], ref[1], ref[2])
			assert.False(t, ok)
		})
	}
}

// A server that serves the organization principal lists no shared tools, so
// muster resolves its tools as the principal's session lists them: connected
// on the first lookup, from the session's catalogue after it, and from the
// server's own listing again once it is registered anew.
func TestResolvePrincipalServerTool(t *testing.T) {
	backend := newBeekeeperBackendServing(t, false,
		mcp.NewTool("capacity", mcp.WithReadOnlyHintAnnotation(true), mcp.WithIdempotentHintAnnotation(true)),
		mcp.NewTool("offer_task", mcp.WithReadOnlyHintAnnotation(false)),
	)
	renewed := newBeekeeperBackendServing(t, false, mcp.NewTool("capacity", mcp.WithReadOnlyHintAnnotation(false)))
	usePrincipals(t, &tokenPrincipals{audiences: []config.PrincipalAudienceConfig{{Audience: "beekeeper", URLs: []string{backend.URL, renewed.URL}}}})
	a := newPrincipalAudienceAggregator(t, backend.URL)
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "org-bumblebee/notes", Namespace: "org-bumblebee"},
		URL:                backend.URL,
		AuthConfig:         &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth},
	}))

	shared, ok := a.ResolveServerTool("org-bumblebee", "beekeeper", "capacity")
	require.False(t, ok, "muster lists no shared tools for the server")
	require.True(t, shared.SessionAuth)

	_, ok = a.ResolvePrincipalServerTool(sessionContext("person-session", "alice"), "beekeeper", "capacity")
	assert.False(t, ok, "a person resolves nothing of the principal's")
	_, ok = a.ResolvePrincipalServerTool(principalContext(), "notes", "add_note")
	assert.False(t, ok, "a server that needs a person's sign-in lists nothing to the principal")
	assert.Empty(t, backend.received(), "neither opens a connection")

	got, ok := a.ResolvePrincipalServerTool(principalContext(), "beekeeper", "capacity")
	require.True(t, ok)
	assert.True(t, got.ReadOnly, "readOnlyHint is the server's answer to the principal")
	assert.True(t, got.IsIdempotent(), "with the tool's other annotations")
	assert.True(t, got.SessionAuth)
	assert.Equal(t, shared.Exposed, got.Exposed)
	requireOnlyThePrincipalsToken(t, backend, mcp.MethodToolsList)
	useGate(t, &recordingGate{})
	answer, err := a.CallToolInternal(principalContext(), got.Exposed, nil)
	require.NoError(t, err, "the resolved name is the one the principal's calls route by")
	require.Len(t, answer.Content, 1)
	assert.Equal(t, "offered", answer.Content[0].(mcp.TextContent).Text)

	got, ok = a.ResolvePrincipalServerTool(principalContext(), "beekeeper", "offer_task")
	require.True(t, ok)
	assert.False(t, got.ReadOnly)
	_, ok = a.ResolvePrincipalServerTool(principalContext(), "beekeeper", "missing")
	assert.False(t, ok, "a tool the principal's listing lacks")
	assert.Len(t, backend.received()[string(mcp.MethodToolsList)], 1, "later lookups and calls read the session's catalogue")

	for name, ref := range map[string][2]string{
		"no server":           {"", "capacity"},
		"no tool":             {"beekeeper", ""},
		"another namespace's": {"org-bumblebee/beekeeper", "capacity"},
		"unknown server":      {"other", "capacity"},
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := a.ResolvePrincipalServerTool(principalContext(), ref[0], ref[1])
			assert.False(t, ok)
		})
	}

	require.NoError(t, a.DeregisterServer("org-bumblebee/beekeeper"))
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "org-bumblebee/beekeeper", Namespace: "org-bumblebee"},
		URL:                renewed.URL,
		AuthConfig:         &api.MCPServerAuth{PrincipalAudience: "beekeeper"},
	}))
	got, ok = a.ResolvePrincipalServerTool(principalContext(), "beekeeper", "capacity")
	require.True(t, ok)
	assert.False(t, got.ReadOnly, "the server registered anew answers for itself")
	requireOnlyThePrincipalsToken(t, renewed, mcp.MethodToolsList)
}

// The hint is read only through a live connection: an entry kept without
// one may describe a server that changed since, so it is listed again, and
// a server that cannot be reached resolves nothing.
func TestResolvePrincipalServerToolReadsOnlyThroughALiveConnection(t *testing.T) {
	const key = "org-bumblebee/beekeeper"
	stale := &oauthstore.Capabilities{Tools: []mcp.Tool{mcp.NewTool("capacity", mcp.WithReadOnlyHintAnnotation(true))}}
	backendNow := func(t *testing.T) *beekeeperBackend {
		return newBeekeeperBackendServing(t, false, mcp.NewTool("capacity", mcp.WithReadOnlyHintAnnotation(false)))
	}

	t.Run("an entry kept without a connection is listed again", func(t *testing.T) {
		backend := backendNow(t)
		usePrincipals(t, &tokenPrincipals{audiences: listing(backend.URL)})
		a := newPrincipalAudienceAggregator(t, backend.URL)
		require.NoError(t, a.capabilityStore.Set(context.Background(), bumblebeePrincipal.SessionID(), key, stale))

		got, ok := a.ResolvePrincipalServerTool(principalContext(), "beekeeper", "capacity")
		require.True(t, ok)
		assert.False(t, got.ReadOnly, "the server's answer now, not the entry kept from before")
		requireOnlyThePrincipalsToken(t, backend, mcp.MethodToolsList)
	})

	t.Run("a server whose connect fails resolves nothing", func(t *testing.T) {
		backend := backendNow(t)
		principals := &tokenPrincipals{err: errors.New("invalid_scope"), audiences: listing(backend.URL)}
		usePrincipals(t, principals)
		a := newPrincipalAudienceAggregator(t, backend.URL)
		require.NoError(t, a.capabilityStore.Set(context.Background(), bumblebeePrincipal.SessionID(), key, stale))

		_, ok := a.ResolvePrincipalServerTool(principalContext(), "beekeeper", "capacity")
		assert.False(t, ok)
		_, ok = a.ResolvePrincipalServerTool(principalContext(), "beekeeper", "capacity")
		assert.False(t, ok, "nor while its connect is in backoff")
		assert.Len(t, principals.requests(), 1, "the backoff holds")
		assert.Empty(t, backend.received())
	})

	t.Run("an entry kept while the connect is in backoff is not read", func(t *testing.T) {
		backend := backendNow(t)
		principals := &tokenPrincipals{audiences: listing(backend.URL)}
		usePrincipals(t, principals)
		a := newPrincipalAudienceAggregator(t, backend.URL)
		a.ssoTracker.MarkSSOFailed(bumblebeePrincipal.Subject(), key)
		require.NoError(t, a.capabilityStore.Set(context.Background(), bumblebeePrincipal.SessionID(), key, stale))

		_, ok := a.ResolvePrincipalServerTool(principalContext(), "beekeeper", "capacity")
		assert.False(t, ok, "no connection, so the entry is not believed")
		assert.Empty(t, principals.requests(), "the backoff holds: no connect is tried")
		assert.Empty(t, backend.received())
	})

	t.Run("a server off the audience's list resolves nothing", func(t *testing.T) {
		backend := backendNow(t)
		principals := &tokenPrincipals{audiences: listing("https://elsewhere.example.com/mcp")}
		usePrincipals(t, principals)
		a := newPrincipalAudienceAggregator(t, backend.URL)
		require.NoError(t, a.capabilityStore.Set(context.Background(), bumblebeePrincipal.SessionID(), key, stale))

		_, ok := a.ResolvePrincipalServerTool(principalContext(), "beekeeper", "capacity")
		assert.False(t, ok)
		assert.Empty(t, principals.requests(), "no token is obtained for it")
		assert.Empty(t, backend.received())
	})
}
