package aggregator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/metatools"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/internal/toolset"
)

func TestPlatformListSelectorReportsUnavailableDefinitions(t *testing.T) {
	a := platformSelectorAggregator(t)
	meta := registerPlatformSelectorMetaTools(t, a)
	previous := api.GetMCPServerManager()
	api.RegisterMCPServerManager(&stubMCPServerManager{err: errors.New("definition store unavailable")})
	t.Cleanup(func() { api.RegisterMCPServerManager(previous) })
	call := func(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
		result, err := meta.ExecuteTool(ctx, name, args)
		if err != nil {
			return nil, err
		}
		return convertToMCPResult(result), nil
	}

	for _, kind := range []string{"core", "workflow"} {
		t.Run(kind, func(t *testing.T) {
			_, err := metatools.ResolveServerSelector(testSessionCtx(), call, kind)
			require.ErrorIs(t, err, api.ErrMCPServerSelectorUnavailable)
		})
	}
}

func TestPendingPlatformConnectorRequiresACommonSelectedTool(t *testing.T) {
	a := platformSelectorAggregator(t)
	presets, err := toolset.NewRegistry(toolset.PresetsConfig{
		"excluded": {
			Include: []toolset.Rule{{Tool: "x_slack_read"}},
			Exclude: []toolset.Rule{{Tool: "x_slack_read"}},
		},
		"read":  {Include: []toolset.Rule{{Pattern: "x_slack_read_*"}}},
		"send":  {Include: []toolset.Rule{{Pattern: "x_slack_send_*"}}},
		"class": {Include: []toolset.Rule{{Pattern: "x_slack_channel_[ab]"}}},
		"remaining-channel": {
			Include: []toolset.Rule{{Pattern: "x_slack_channel_[a-z]"}},
			Exclude: []toolset.Rule{{Pattern: "x_slack_channel_[a-l]"}, {Pattern: "x_slack_channel_[n-z]"}},
		},
	})
	require.NoError(t, err)
	registerPlatformSelectorMetaTools(t, a, metatools.WithPresets(presets))
	previous := api.GetOAuthHandler()
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() { api.RegisterOAuthHandler(previous) })
	for _, tt := range []struct {
		name   string
		bound  string
		header string
	}{
		{name: "disjoint toolsets", bound: "tool:x_slack_read", header: "tool:x_slack_send"},
		{name: "disjoint preset patterns", bound: "preset:read", header: "preset:send"},
		{name: "excluded exact include", bound: "preset:excluded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := toolset.ContextWithBound(testSessionCtx(), []string{tt.bound})
			if tt.header != "" {
				ctx = toolset.ContextWithSource(ctx, toolset.Source{Present: true, Raw: tt.header})
			}
			auth := NewAuthToolProvider(a)
			args := map[string]any{"server": "slack"}
			absent, err := auth.ExecuteTool(ctx, "auth_login", args)
			require.NoError(t, err)
			require.True(t, absent.IsError)
			registerPlatformSelectorAuthServer(t, a, platformSlack)
			hidden, err := auth.ExecuteTool(ctx, "auth_login", args)
			require.NoError(t, err)
			require.True(t, hidden.IsError, resultText(hidden))
			assert.Equal(t, resultText(absent), resultText(hidden))
			assert.Empty(t, challenges.challenged)
			require.NoError(t, a.registry.Deregister(platformSlack))
		})
	}
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	for _, preset := range []string{"class", "remaining-channel"} {
		t.Run(preset, func(t *testing.T) {
			previous := len(challenges.challenged)
			ctx := toolset.ContextWithBound(testSessionCtx(), []string{"preset:" + preset})
			result, err := NewAuthToolProvider(a).ExecuteTool(ctx, "auth_login", map[string]any{"server": "slack"})
			require.NoError(t, err)
			require.False(t, result.IsError, resultText(result))
			require.Len(t, challenges.challenged, previous+1)
			assert.Equal(t, platformSlack, challenges.challenged[previous].ServerName)
		})
	}
}

func TestScopedResourcesRequireASelectedToolForEitherSpelling(t *testing.T) {
	a := platformSelectorAggregator(t)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"preset:documents"})
	client := &selectorResourceClient{mockMCPClient: mockMCPClient{
		resources: []mcp.Resource{{URI: "slack://guide", Name: "guide"}},
	}}
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: platformSlack}, client))
	presets, err := toolset.NewRegistry(toolset.PresetsConfig{
		"documents": {Include: []toolset.Rule{{Server: platformSlack}}},
	})
	require.NoError(t, err)
	meta := registerPlatformSelectorMetaTools(t, a, metatools.WithPresets(presets))

	shows, scoped := api.ToolsetShows(ctx)
	require.True(t, scoped)
	assert.False(t, shows(platformSlack), "connector configuration uses the ordinary toolset scope")
	for _, selector := range []string{"slack", platformSlack} {
		result, err := meta.ExecuteTool(ctx, "get_resource", map[string]any{"uri": "slack://guide", "server": selector})
		require.NoError(t, err)
		assert.True(t, result.IsError, resultText(result))
	}
	assert.Zero(t, client.reads)

	require.NoError(t, a.registry.Deregister(platformSlack))
	withTool := &selectorResourceClient{mockMCPClient: mockMCPClient{
		tools: []mcp.Tool{mcp.NewTool("read")}, resources: client.resources,
	}}
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: platformSlack}, withTool))
	for _, selector := range []string{"slack", platformSlack} {
		result, err := meta.ExecuteTool(ctx, "get_resource", map[string]any{"uri": "slack://guide", "server": selector})
		require.NoError(t, err)
		require.False(t, result.IsError, resultText(result))
		assert.Equal(t, "the Slack guide", resultText(result))
	}
}

func TestPlatformListSelectorRefreshesASoleRolledConnector(t *testing.T) {
	t.Run("list", func(t *testing.T) { testPlatformSelectorRefresh(t, false) })
	t.Run("read", func(t *testing.T) { testPlatformSelectorRefresh(t, true) })
}

func TestResourceSelectorRefreshesBeforeChoosingBetweenPlatformConnectors(t *testing.T) {
	t.Run("refresh reveals another match", func(t *testing.T) { testResourceSelectorWithRolledConnector(t, "old", "channels", false) })
	t.Run("failed refresh cannot rule out another match", func(t *testing.T) { testResourceSelectorWithRolledConnector(t, "old", "channels", true) })
	t.Run("refresh clears stale ambiguity", func(t *testing.T) { testResourceSelectorWithRolledConnector(t, "channels", "old", false) })
}

func testResourceSelectorWithRolledConnector(t *testing.T, cached, current string, failList bool) {
	t.Helper()
	a := platformSelectorAggregator(t)
	cache := oauthstore.NewInMemoryCapabilityStore(time.Hour)
	t.Cleanup(cache.Stop)
	a.capabilityStore = cache
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"tool:x_slack_channels", "tool:x_chat_channels"})
	session := getSessionIDFromContext(ctx)
	resource := mcp.NewResource("slack://guide", "guide")
	first := &selectorResourceClient{mockMCPClient: mockMCPClient{
		tools: []mcp.Tool{mcp.NewTool("channels")}, resources: []mcp.Resource{resource},
	}}
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: platformSlack}, first))
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: otherSlack, ToolPrefix: "chat"},
		URL:                "http://127.0.0.1:1/mcp", AuthConfig: &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth},
	}))
	require.NoError(t, cache.Set(ctx, session, otherSlack, &oauthstore.Capabilities{
		Tools: []mcp.Tool{mcp.NewTool(cached)}, ListedAt: time.Now().Add(-time.Minute),
	}))
	require.NoError(t, a.authStore.MarkAuthenticated(ctx, session, otherSlack))
	getServerInfo(t, a.registry, otherSlack).MarkRolled()
	second := &rolledResourceClient{notifMockClient: notifMockClient{
		tools: []mcp.Tool{mcp.NewTool(current)}, resources: []mcp.Resource{resource}, capabilities: declaring(true, false),
	}, failList: failList}
	a.connPool.Put(session, otherSlack, second)
	meta := registerPlatformSelectorMetaTools(t, a)

	if failList {
		// A normal list may serve cached tools after a failed refresh.
		// Server selection still needs a successful refresh.
		listed, err := meta.ExecuteTool(ctx, "list_tools", nil)
		require.NoError(t, err)
		require.False(t, listed.IsError, resultText(listed))
		assert.Contains(t, resultText(listed), "x_slack_channels")
	}

	result, err := meta.ExecuteTool(ctx, "get_resource", map[string]any{"uri": resource.URI, "server": "slack"})
	require.NoError(t, err)
	if current == "old" {
		require.False(t, result.IsError, resultText(result))
		assert.Equal(t, platformSlack, result.Meta[metatools.MetaKeyResolvedServer])
		assert.Equal(t, 1, first.reads)
		assert.Zero(t, second.reads)
		return
	}
	require.True(t, result.IsError, resultText(result))
	if failList {
		assert.Contains(t, resultText(result), "server lookup temporarily unavailable")
		assert.NotContains(t, resultText(result), otherSlack)
		retry, err := meta.ExecuteTool(ctx, "get_resource", map[string]any{"uri": resource.URI, "server": "slack"})
		require.NoError(t, err)
		require.True(t, retry.IsError, resultText(retry))
		assert.Contains(t, resultText(retry), "server lookup temporarily unavailable")
	} else {
		assert.Contains(t, resultText(result), "ambiguous")
		assert.Contains(t, resultText(result), platformSlack)
		assert.Contains(t, resultText(result), otherSlack)
	}
	assert.Zero(t, first.reads)
	assert.Zero(t, second.reads)
}

func testPlatformSelectorRefresh(t *testing.T, read bool) {
	t.Helper()
	a := platformSelectorAggregator(t)
	cache := oauthstore.NewInMemoryCapabilityStore(time.Hour)
	t.Cleanup(cache.Stop)
	a.capabilityStore = cache
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"tool:x_slack_channels"})
	session := getSessionIDFromContext(ctx)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	require.NoError(t, a.authStore.MarkAuthenticated(ctx, session, platformSlack))
	require.NoError(t, cache.Set(ctx, session, platformSlack, &oauthstore.Capabilities{
		Tools: []mcp.Tool{mcp.NewTool("old")}, ListedAt: time.Now().Add(-time.Minute),
	}))
	getServerInfo(t, a.registry, platformSlack).MarkRolled()
	a.connPool.Put(session, platformSlack, &rolledResourceClient{notifMockClient: notifMockClient{
		tools: []mcp.Tool{mcp.NewTool("channels")}, resources: []mcp.Resource{mcp.NewResource("slack://guide", "guide")},
		capabilities: declaring(true, false),
	}})
	meta := registerPlatformSelectorMetaTools(t, a)

	if read {
		result, err := meta.ExecuteTool(ctx, "get_resource", map[string]any{"uri": "slack://guide", "server": "slack"})
		require.NoError(t, err)
		require.False(t, result.IsError, resultText(result))
		assert.Equal(t, platformSlack, result.Meta[metatools.MetaKeyResolvedServer])
		assert.Equal(t, "Slack guide after rollout", resultText(result))
		return
	}
	selected, err := meta.ExecuteTool(ctx, "list_tools", map[string]any{metatools.ArgResolveServer: "slack"})
	require.NoError(t, err)
	require.False(t, selected.IsError, resultText(selected))
	assert.Equal(t, platformSlack, selected.Meta[metatools.MetaKeyResolvedServer])
	listed, err := meta.ExecuteTool(ctx, "list_tools", nil)
	require.NoError(t, err)
	require.False(t, listed.IsError, resultText(listed))
	assert.Contains(t, resultText(listed), "x_slack_channels")
}

type rolledResourceClient struct {
	notifMockClient
	reads    int
	failList bool
}

func (c *rolledResourceClient) ListTools(ctx context.Context) ([]mcp.Tool, error) {
	if c.failList {
		return nil, errors.New("connector tools temporarily unavailable")
	}
	return c.notifMockClient.ListTools(ctx)
}

func (c *rolledResourceClient) ReadResource(_ context.Context, uri string) (*mcp.ReadResourceResult, error) {
	c.reads++
	return &mcp.ReadResourceResult{Contents: []mcp.ResourceContents{
		mcp.TextResourceContents{URI: uri, Text: "Slack guide after rollout"},
	}}, nil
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
	other := &selectorResourceClient{mockMCPClient: mockMCPClient{
		resources: []mcp.Resource{{URI: "slack://guide", Name: "organization guide"}},
	}}
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: "org-a/slack"}, other))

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
	for _, selector := range []string{"slack", platformSlack} {
		selected := map[string]any{"uri": "slack://guide", "server": selector}
		description, err := meta.ExecuteTool(ctx, "describe_resource", selected)
		require.NoError(t, err)
		require.False(t, description.IsError, resultText(description))
		assert.Contains(t, resultText(description), platformSlack)
		assert.NotContains(t, resultText(description), "organization guide")
	}
	assert.Zero(t, client.reads, "the metadata path never reads contents")
	for _, selector := range []string{"slack", platformSlack} {
		result, err := meta.ExecuteTool(scoped, "get_resource", map[string]any{"uri": "slack://guide", "server": selector})
		require.NoError(t, err)
		require.False(t, result.IsError, resultText(result))
		assert.Equal(t, "the Slack guide", resultText(result))
		assert.Equal(t, platformSlack, result.Meta[metatools.MetaKeyResolvedServer])
	}
	assert.Zero(t, other.reads, "neither spelling reaches the organization connector")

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
	assert.Equal(t, 3, client.reads, "the request header cannot widen the bound toolset")

	registerPlatformSelectorAuthServer(t, a, otherSlack)
	result, err := meta.ExecuteTool(ctx, "get_resource", args)
	require.NoError(t, err)
	require.True(t, result.IsError, resultText(result))
	assert.Contains(t, resultText(result), platformSlack)
	assert.Contains(t, resultText(result), otherSlack)
	assert.Equal(t, 3, client.reads, "the ambiguous read never reaches the backend")
}
