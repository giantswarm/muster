package aggregator

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/metatools"
	"github.com/giantswarm/muster/v5/internal/toolset"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

const (
	platformSlack = "public-agents/slack"
	otherSlack    = "shared-agents/slack"
)

func platformSelectorAggregator(t *testing.T) *AggregatorServer {
	t.Helper()
	api.RegisterPlatformNamespaces([]string{"shared-agents", "public-agents"})
	t.Cleanup(func() { api.RegisterPlatformNamespaces(nil) })
	useVisibility(t, api.ServersOfNamespacesVisible("muster", []string{"muster", "public-agents", "shared-agents", "org-a"}))
	return newSuspensionTestServer(t)
}

func TestPlatformServerSelectorAuth(t *testing.T) {
	tests := []struct {
		name       string
		registered []string
		selector   string
		wantKey    string
	}{
		{"bare platform name", []string{platformSlack}, "slack", platformSlack},
		{"muster namespace wins", []string{"slack", platformSlack}, "slack", "slack"},
		{"full key stays exact", []string{"slack", platformSlack, otherSlack}, platformSlack, platformSlack},
		{"organization name is not an alias", []string{"org-a/slack"}, "slack", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := platformSelectorAggregator(t)
			for _, name := range tt.registered {
				registerPlatformSelectorAuthServer(t, a, name)
			}
			challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
			api.RegisterOAuthHandler(challenges)
			t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
			ctx := testSessionCtx()
			auth := NewAuthToolProvider(a)
			login, err := auth.ExecuteTool(ctx, "auth_login", map[string]any{"server": tt.selector})
			require.NoError(t, err)
			if tt.wantKey == "" {
				assert.True(t, login.IsError)
				assert.Contains(t, resultText(login), "not found")
				assert.Empty(t, challenges.challenged)
				return
			}
			require.False(t, login.IsError, resultText(login))
			require.Len(t, challenges.challenged, 1)
			assert.Equal(t, tt.wantKey, challenges.challenged[0].ServerName)
			assert.Contains(t, resultText(login), tt.wantKey)

			sessionID := getSessionIDFromContext(ctx)
			require.NoError(t, a.authStore.MarkAuthenticated(ctx, sessionID, tt.wantKey))
			status, err := auth.ExecuteTool(ctx, "auth_status", map[string]any{"server": tt.selector})
			require.NoError(t, err)
			require.False(t, status.IsError, resultText(status))
			servers := status.StructuredContent.(pkgoauth.AuthStatusResponse).Servers
			require.Len(t, servers, 1)
			assert.Equal(t, tt.wantKey, servers[0].Name)
			assert.Equal(t, pkgoauth.SessionServerStatusConnected, servers[0].Status)

			logout, err := auth.ExecuteTool(ctx, "auth_logout", map[string]any{"server": tt.selector})
			require.NoError(t, err)
			require.False(t, logout.IsError, resultText(logout))
			assert.Contains(t, resultText(logout), "Successfully logged out from '"+tt.wantKey+"'")
			connected, err := a.authStore.IsAuthenticated(ctx, sessionID, tt.wantKey)
			require.NoError(t, err)
			assert.False(t, connected)
		})
	}
}

func registerPlatformSelectorAuthServer(t *testing.T, a *AggregatorServer, name string) {
	t.Helper()
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: name},
		URL:                "http://127.0.0.1:1/mcp",
		AuthInfo:           &AuthInfo{Issuer: "https://idp.example.com", Scope: "mcp:read"},
		AuthConfig:         &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth},
	}))
}

func TestPlatformServerSelectorHidesAnInvisibleMatch(t *testing.T) {
	a := platformSelectorAggregator(t)
	useVisibility(t, api.ServersOfNamespacesVisible("muster", []string{"muster"}))
	auth := NewAuthToolProvider(a)
	ctx := testSessionCtx()
	args := map[string]any{"server": "slack"}
	tools := []string{"auth_login", "auth_logout", "auth_status"}
	absent := make(map[string]*api.CallToolResult)
	for _, tool := range tools {
		result, err := auth.ExecuteTool(ctx, tool, args)
		require.NoError(t, err)
		absent[tool] = result
	}
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	for _, tool := range tools {
		hidden, err := auth.ExecuteTool(ctx, tool, args)
		require.NoError(t, err)
		assert.True(t, absent[tool].IsError, tool)
		assert.Equal(t, absent[tool], hidden, tool)
	}
}

func TestPlatformServerSelectorIgnoresAHiddenLocalMatch(t *testing.T) {
	a := platformSelectorAggregator(t)
	ctx := testSessionCtx()
	useVisibility(t, api.ServersOfNamespacesVisible("muster", []string{"public-agents"}))
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })

	auth := NewAuthToolProvider(a)
	args := map[string]any{"server": "slack"}
	withoutLocal, err := auth.ExecuteTool(ctx, "auth_login", args)
	require.NoError(t, err)
	require.False(t, withoutLocal.IsError, resultText(withoutLocal))

	registerPlatformSelectorAuthServer(t, a, "slack")
	withHiddenLocal, err := auth.ExecuteTool(ctx, "auth_login", args)
	require.NoError(t, err)
	assert.Equal(t, withoutLocal, withHiddenLocal)

	useVisibility(t, api.AllServersVisible())
	registerPlatformSelectorMetaTools(t, a)
	scoped := toolset.ContextWithBound(ctx, []string{"server:" + platformSlack})
	withScopedLocal, err := auth.ExecuteTool(scoped, "auth_login", args)
	require.NoError(t, err)
	assert.Equal(t, withoutLocal, withScopedLocal)
	require.Len(t, challenges.challenged, 3)
	for _, challenge := range challenges.challenged {
		assert.Equal(t, platformSlack, challenge.ServerName)
	}
}

func TestWorkflowAuthStepUsesAnExactServerKey(t *testing.T) {
	a := platformSelectorAggregator(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	previous := api.GetAggregator()
	api.RegisterAggregator(workflowAuthDispatcher{server: a})
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() {
		api.RegisterAggregator(previous)
		api.RegisterOAuthHandler(nil)
	})

	step := api.WorkflowStep{ID: "login", Tool: "core_auth_login", Args: map[string]any{"server": "slack"}}
	ctx := testSessionCtx()
	workflowCaller := api.NewToolCaller()
	result, err := workflowCaller.CallToolInternal(ctx, step.Tool, step.Args)
	require.NoError(t, err)
	require.True(t, result.IsError)
	contents := result.Content[0].(mcp.TextContent)
	assert.Contains(t, contents.Text, "Server 'slack' not found")
	assert.Empty(t, challenges.challenged)

	step.Args["server"] = platformSlack
	result, err = workflowCaller.CallToolInternal(ctx, step.Tool, step.Args)
	require.NoError(t, err)
	assert.False(t, result.IsError)
	require.Len(t, challenges.challenged, 1)
	assert.Equal(t, platformSlack, challenges.challenged[0].ServerName)

}

// workflowAuthDispatcher wires the Workflow caller to the aggregator's real
// dispatch and tool availability without starting a service listener.
type workflowAuthDispatcher struct {
	api.AggregatorHandler
	server *AggregatorServer
}

func (d workflowAuthDispatcher) IsToolAvailable(tool string) bool {
	return d.server.IsToolAvailable(tool)
}

func (d workflowAuthDispatcher) CallToolInternal(ctx context.Context, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	return d.server.CallToolInternal(ctx, tool, args)
}

func TestPlatformServerSelectorRefusesAnAmbiguousMatch(t *testing.T) {
	a := platformSelectorAggregator(t)
	ctx := testSessionCtx()
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	// A server refused because the other server keeps their shared tool
	// prefix still has a visible definition without a registry entry.
	previous := api.GetMCPServerManager()
	api.RegisterMCPServerManager(&stubMCPServerManager{servers: map[string]api.MCPServerInfo{
		otherSlack: {Name: "slack", Namespace: "shared-agents", Key: otherSlack},
	}})
	t.Cleanup(func() { api.RegisterMCPServerManager(previous) })
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })

	login, err := NewAuthToolProvider(a).ExecuteTool(ctx, "auth_login", map[string]any{"server": "slack"})
	require.NoError(t, err)
	require.True(t, login.IsError)
	assert.Contains(t, resultText(login), platformSlack)
	assert.Contains(t, resultText(login), otherSlack)
	assert.Empty(t, challenges.challenged)

	status, err := NewAuthToolProvider(a).ExecuteTool(ctx, "auth_status", map[string]any{"server": "slack", "auth_urls": true})
	require.NoError(t, err)
	require.True(t, status.IsError)
	assert.Contains(t, resultText(status), platformSlack)
	assert.Contains(t, resultText(status), otherSlack)
	assert.Empty(t, challenges.challenged)

	useVisibility(t, api.ServersOfNamespacesVisible("muster", []string{"public-agents"}))
	login, err = NewAuthToolProvider(a).ExecuteTool(ctx, "auth_login", map[string]any{"server": "slack"})
	require.NoError(t, err)
	require.False(t, login.IsError, resultText(login))
	require.Len(t, challenges.challenged, 1)
	assert.Equal(t, platformSlack, challenges.challenged[0].ServerName)

	useVisibility(t, api.AllServersVisible())
	registerPlatformSelectorAuthServer(t, a, otherSlack)
	session := getSessionIDFromContext(ctx)
	for _, key := range []string{platformSlack, otherSlack} {
		require.NoError(t, a.authStore.MarkAuthenticated(ctx, session, key))
	}
	logout, err := NewAuthToolProvider(a).ExecuteTool(ctx, "auth_logout", map[string]any{"server": "slack"})
	require.NoError(t, err)
	require.True(t, logout.IsError)
	assert.Contains(t, resultText(logout), platformSlack)
	assert.Contains(t, resultText(logout), otherSlack)
	for _, key := range []string{platformSlack, otherSlack} {
		connected, err := a.authStore.IsAuthenticated(ctx, session, key)
		require.NoError(t, err)
		assert.True(t, connected, key)
	}
}

func registerPlatformSelectorMetaTools(t *testing.T, a *AggregatorServer, opts ...metatools.AdapterOption) *metatools.Adapter {
	t.Helper()
	meta := metatools.NewAdapter(opts...)
	previousData, previousMeta := api.GetMetaToolsDataProvider(), api.GetMetaTools()
	api.RegisterMetaToolsDataProvider(a)
	api.RegisterMetaTools(meta)
	t.Cleanup(func() {
		api.RegisterMetaToolsDataProvider(previousData)
		api.RegisterMetaTools(previousMeta)
	})
	return meta
}

func TestPlatformServerSelectorResourceRead(t *testing.T) {
	a := platformSelectorAggregator(t)
	ctx := testSessionCtx()
	client := &selectorResourceClient{mockMCPClient: mockMCPClient{
		tools: []mcp.Tool{mcp.NewTool("read")},
		resources: []mcp.Resource{
			{URI: "slack://guide", Name: "guide"},
			{URI: "slack://logo", Name: "logo"},
		},
	}}
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: platformSlack}, client))
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: "org-a/slack"}, &mockMCPClient{
		resources: []mcp.Resource{{URI: "slack://guide", Name: "organization guide"}},
	}))

	presets, err := toolset.NewRegistry(toolset.PresetsConfig{
		"slack-resources": {Include: []toolset.Rule{{Server: platformSlack}}},
		"composed":        {Include: []toolset.Rule{{Preset: "slack-resources"}}},
		"excluded": {
			Include: []toolset.Rule{{Preset: "composed"}},
			Exclude: []toolset.Rule{{Server: platformSlack}},
		},
	})
	require.NoError(t, err)
	meta := registerPlatformSelectorMetaTools(t, a, metatools.WithPresets(presets))
	args := map[string]any{"uri": "slack://guide", "server": "slack"}

	scoped := toolset.ContextWithBound(ctx, []string{"server:" + platformSlack})
	scoped = toolset.ContextWithSource(scoped, toolset.Source{Present: true, Raw: "preset:composed"})
	description, err := meta.ExecuteTool(ctx, "describe_resource", args)
	require.NoError(t, err)
	require.False(t, description.IsError, resultText(description))
	assert.Contains(t, resultText(description), platformSlack)

	result, err := meta.ExecuteTool(scoped, "get_resource", args)
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	assert.Equal(t, "the Slack guide", resultText(result))
	assert.Equal(t, platformSlack, result.Meta[metatools.MetaKeyResolvedServer])

	logo, err := meta.ExecuteTool(scoped, "get_resource", map[string]any{"uri": "slack://logo", "server": "slack"})
	require.NoError(t, err)
	require.False(t, logo.IsError, resultText(logo))
	require.Len(t, logo.Content, 2)
	embedded, ok := mcp.AsEmbeddedResource(logo.Content[1])
	require.True(t, ok)
	assert.Equal(t, mcp.BlobResourceContents{URI: "slack://logo", MIMEType: "image/png", Blob: "AAH/"}, embedded.Resource)

	excluded := toolset.ContextWithBound(ctx, []string{"preset:excluded"})
	excluded = toolset.ContextWithSource(excluded, toolset.Source{Present: true, Raw: "server:" + platformSlack})
	refused, err := meta.ExecuteTool(excluded, "get_resource", args)
	require.NoError(t, err)
	require.True(t, refused.IsError)
	assert.Contains(t, resultText(refused), "not found")
	assert.Equal(t, 2, client.reads, "the request header cannot widen the bound toolset")

	registerPlatformSelectorAuthServer(t, a, otherSlack)
	result, err = meta.ExecuteTool(ctx, "get_resource", args)
	require.NoError(t, err)
	require.True(t, result.IsError, resultText(result))
	assert.Contains(t, resultText(result), platformSlack)
	assert.Contains(t, resultText(result), otherSlack)
	assert.Equal(t, 2, client.reads, "the ambiguous read never reaches the backend")
}

func TestPlatformServerSelectorListRespectsToolset(t *testing.T) {
	a := platformSelectorAggregator(t)
	ctx := testSessionCtx()
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: platformSlack}, &mockMCPClient{
		tools: []mcp.Tool{{Name: "channels"}},
	}))
	registerPlatformSelectorAuthServer(t, a, otherSlack)
	presets, err := toolset.NewRegistry(toolset.PresetsConfig{
		"slack": {Include: []toolset.Rule{{Server: "slack"}}},
	})
	require.NoError(t, err)
	meta := registerPlatformSelectorMetaTools(t, a, metatools.WithPresets(presets))
	resolveArgs := map[string]any{metatools.ArgResolveServer: "slack"}

	result, err := meta.ExecuteTool(ctx, metatools.ToolListTools, resolveArgs)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, resultText(result), platformSlack)
	assert.Contains(t, resultText(result), otherSlack, "a server without listed tools still counts")

	scoped := toolset.ContextWithBound(ctx, []string{"server:" + platformSlack})
	result, err = meta.ExecuteTool(scoped, metatools.ToolListTools, resolveArgs)
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	assert.Equal(t, platformSlack, result.Meta[metatools.MetaKeyResolvedServer])
	tools, err := meta.ExecuteTool(scoped, metatools.ToolListTools, nil)
	require.NoError(t, err)
	require.False(t, tools.IsError, resultText(tools))
	assert.Contains(t, resultText(tools), "x_slack_channels")

	for _, selection := range []string{"server:slack", "preset:slack"} {
		scoped := toolset.ContextWithBound(ctx, []string{selection})
		result, err := meta.ExecuteTool(scoped, metatools.ToolListTools, resolveArgs)
		require.NoError(t, err)
		assert.False(t, result.IsError)
		assert.Empty(t, result.Meta)
		assert.Equal(t, "MCP server slack not found", resultText(result))
		tools, err := meta.ExecuteTool(scoped, metatools.ToolListTools, nil)
		require.NoError(t, err)
		require.False(t, tools.IsError, resultText(tools))
		assert.NotContains(t, resultText(tools), "x_slack_channels")
	}

	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: "slack", ToolPrefix: "muster_slack"}, &mockMCPClient{
		tools: []mcp.Tool{{Name: "channels"}},
	}))
	for _, selection := range []string{"server:slack", "preset:slack"} {
		scoped := toolset.ContextWithBound(ctx, []string{selection})
		tools, err := meta.ExecuteTool(scoped, metatools.ToolListTools, nil)
		require.NoError(t, err)
		require.False(t, tools.IsError, resultText(tools))
		assert.Contains(t, resultText(tools), "x_muster_slack_channels")
		assert.NotContains(t, resultText(tools), "x_slack_channels")
	}
}

type selectorResourceClient struct {
	mockMCPClient
	reads int
}

func (c *selectorResourceClient) ReadResource(_ context.Context, uri string) (*mcp.ReadResourceResult, error) {
	c.reads++
	if uri == "slack://logo" {
		return &mcp.ReadResourceResult{Contents: []mcp.ResourceContents{
			mcp.BlobResourceContents{URI: uri, MIMEType: "image/png", Blob: "AAH/"},
		}}, nil
	}
	return &mcp.ReadResourceResult{Contents: []mcp.ResourceContents{
		mcp.TextResourceContents{URI: uri, Text: "the Slack guide"},
	}}, nil
}
