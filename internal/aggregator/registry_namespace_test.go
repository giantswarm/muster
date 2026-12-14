package aggregator

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// TestServerRegistry_TenantServersCarryTheirNamespace: a server called github
// in muster's namespace and one in org-a are both registered. The first keeps
// today's tool names; the second's carry its namespace, also with a
// toolPrefix, and each exposed name resolves to its own server.
func TestServerRegistry_TenantServersCarryTheirNamespace(t *testing.T) {
	ctx := context.Background()
	registry := NewServerRegistry("x")
	tools := func() *mockMCPClient { return &mockMCPClient{tools: []mcp.Tool{{Name: "create_issue"}}} }

	require.NoError(t, registry.Register(ctx, ServerRegistration{Name: "github", Namespace: "agent-platform"}, tools()))
	require.NoError(t, registry.Register(ctx, ServerRegistration{Name: "org-a/github", Namespace: "org-a"}, tools()))
	require.NoError(t, registry.Register(ctx, ServerRegistration{Name: "org-b/github", Namespace: "org-b", ToolPrefix: "gh"}, tools()))

	var names []string
	for _, tool := range registry.GetAllTools() {
		names = append(names, tool.Name)
	}
	assert.ElementsMatch(t, []string{"x_github_create_issue", "x_org-a_github_create_issue", "x_org-b_gh_create_issue"}, names)

	for exposed, want := range map[string]string{
		"x_github_create_issue":       "github",
		"x_org-a_github_create_issue": "org-a/github",
		"x_org-b_gh_create_issue":     "org-b/github",
	} {
		server, original, err := registry.ResolveToolName(exposed)
		require.NoError(t, err)
		assert.Equal(t, want, server)
		assert.Equal(t, "create_issue", original)
	}

	assert.Equal(t, "x_org-a_github_", registry.ExposedToolPrefix("org-a/github"))
	assert.Equal(t, []string{"org-a/github"}, registry.ServersInNameSpaceOf("x_org-a_github_create_issue", nil))
}

// TestServerRegistry_PlatformNamespaceServersKeepTheirOldNames: a server of
// a platform namespace exposes its tools under the names it had in muster's
// namespace, under its namespaced key: a tool that already carries the
// server's prefix is not prefixed twice (x_slack_send_message), and each
// name resolves to the server's key.
func TestServerRegistry_PlatformNamespaceServersKeepTheirOldNames(t *testing.T) {
	api.RegisterPlatformNamespaces([]string{"public-agents"})
	t.Cleanup(func() { api.RegisterPlatformNamespaces(nil) })
	ctx := context.Background()
	registry := NewServerRegistry("x")

	require.NoError(t, registry.Register(ctx, ServerRegistration{Name: "public-agents/slack", Namespace: "public-agents"}, &mockMCPClient{tools: []mcp.Tool{{Name: "slack_send_message"}}}))
	require.NoError(t, registry.Register(ctx, ServerRegistration{Name: "public-agents/github", Namespace: "public-agents"}, &mockMCPClient{tools: []mcp.Tool{{Name: "get_me"}}}))

	var names []string
	for _, tool := range registry.GetAllTools() {
		names = append(names, tool.Name)
	}
	assert.ElementsMatch(t, []string{"x_slack_send_message", "x_github_get_me"}, names)

	server, original, err := registry.ResolveToolName("x_slack_send_message")
	require.NoError(t, err)
	assert.Equal(t, "public-agents/slack", server)
	assert.Equal(t, "slack_send_message", original)
	assert.Equal(t, "x_github_", registry.ExposedToolPrefix("public-agents/github"))
	assert.Equal(t, []string{"public-agents/github"}, registry.ServersInNameSpaceOf("x_github_get_me", nil))
}
