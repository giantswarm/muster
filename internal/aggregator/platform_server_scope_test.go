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
}

func TestResourceReadRefusesAChangedPlatformSelection(t *testing.T) {
	a := platformSelectorAggregator(t)
	ctx := testSessionCtx()
	add := func(key string) *selectorResourceClient {
		client := &selectorResourceClient{mockMCPClient: mockMCPClient{
			resources: []mcp.Resource{{URI: "slack://guide", Name: "guide"}},
		}}
		require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: key}, client))
		return client
	}
	platform := add(platformSlack)
	meta := registerPlatformSelectorMetaTools(t, a)
	selection, err := meta.ExecuteTool(ctx, "list_tools", map[string]any{metatools.ArgResolveServer: "slack"})
	require.NoError(t, err)
	require.Equal(t, platformSlack, selection.Meta[metatools.MetaKeyResolvedServer])
	local := add("slack")
	result, err := meta.ExecuteTool(ctx, "get_resource", map[string]any{
		"uri": "slack://guide", "server": "slack",
		metatools.ArgExpectedServer: selection.Meta[metatools.MetaKeyResolvedServer],
	})
	require.NoError(t, err)
	require.True(t, result.IsError, resultText(result))
	assert.Contains(t, resultText(result), "selection")
	assert.Zero(t, local.reads)
	assert.Zero(t, platform.reads)
}

func TestPlatformListSelectorRefreshesASoleRolledConnector(t *testing.T) {
	a := platformSelectorAggregator(t)
	cache := oauthstore.NewInMemoryCapabilityStore(time.Hour)
	t.Cleanup(cache.Stop)
	a.capabilityStore = cache
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"tool:x_slack_channels"})
	session := getSessionIDFromContext(ctx)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	require.NoError(t, cache.Set(ctx, session, platformSlack, &oauthstore.Capabilities{
		Tools: []mcp.Tool{mcp.NewTool("old")}, ListedAt: time.Now().Add(-time.Minute),
	}))
	getServerInfo(t, a.registry, platformSlack).MarkRolled()
	a.connPool.Put(session, platformSlack, &notifMockClient{tools: []mcp.Tool{mcp.NewTool("channels")}})
	meta := registerPlatformSelectorMetaTools(t, a)

	selected, err := meta.ExecuteTool(ctx, "list_tools", map[string]any{metatools.ArgResolveServer: "slack"})
	require.NoError(t, err)
	require.False(t, selected.IsError, resultText(selected))
	assert.Equal(t, platformSlack, selected.Meta[metatools.MetaKeyResolvedServer])
	listed, err := meta.ExecuteTool(ctx, "list_tools", nil)
	require.NoError(t, err)
	require.False(t, listed.IsError, resultText(listed))
	assert.Contains(t, resultText(listed), "x_slack_channels")
}
