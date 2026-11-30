package aggregator

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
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
