package aggregator

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
	"github.com/giantswarm/muster/v5/internal/metatools"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/internal/toolset"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
)

type selectorCapabilityStore struct {
	oauthstore.CapabilityStore
	reads     int
	afterRead func()
}

func TestFullKeyLogoutWithToolOnlyScope(t *testing.T) {
	a := platformSelectorAggregator(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	registerPlatformSelectorAuthServer(t, a, "slack")
	meta := registerPlatformSelectorMetaTools(t, a)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"tool:core_auth_logout"})
	session := getSessionIDFromContext(ctx)
	for _, tt := range []struct {
		name, key string
		exact     bool
	}{
		{"qualified key", platformSlack, false},
		{"local key", "slack", false},
		{"previously selected local key", "slack", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, a.authStore.MarkAuthenticated(ctx, session, tt.key))
			result, err := meta.ExecuteTool(ctx, "call_tool", map[string]any{
				"name": "core_auth_logout", "arguments": map[string]any{"server": tt.key, api.ExactAuthServerArg: tt.exact},
			})
			require.NoError(t, err)
			require.False(t, result.IsError, resultText(result))
			authenticated, err := a.authStore.IsAuthenticated(ctx, session, tt.key)
			require.NoError(t, err)
			assert.False(t, authenticated)
		})
	}
}

func TestPresetExcludingAllConnectorToolsRefusesSignIn(t *testing.T) {
	a := platformSelectorAggregator(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	presets, err := toolset.NewRegistry(toolset.PresetsConfig{
		"excluded": {
			Include: []toolset.Rule{{Server: platformSlack}},
			Exclude: []toolset.Rule{{Pattern: "x_slack_*"}},
		},
	})
	require.NoError(t, err)
	registerPlatformSelectorMetaTools(t, a, metatools.WithPresets(presets))
	previous := api.GetOAuthHandler()
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() { api.RegisterOAuthHandler(previous) })
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"preset:excluded"})
	result, err := NewAuthToolProvider(a).ExecuteTool(ctx, "auth_login", map[string]any{"server": "slack"})
	require.NoError(t, err)
	require.True(t, result.IsError, resultText(result))
	assert.Contains(t, resultText(result), "not found")
	assert.Empty(t, challenges.challenged)
}

func TestScopedBareLogoutUsesTheSameConnectorAsStatus(t *testing.T) {
	a := platformSelectorAggregator(t)
	for _, key := range []string{"slack", platformSlack} {
		registerPlatformSelectorAuthServer(t, a, key)
	}
	registerPlatformSelectorMetaTools(t, a)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"tool:core_auth_logout", "server:" + platformSlack})
	session := getSessionIDFromContext(ctx)
	for _, key := range []string{"slack", platformSlack} {
		require.NoError(t, a.authStore.MarkAuthenticated(ctx, session, key))
	}
	auth := NewAuthToolProvider(a)
	args := map[string]any{"server": "slack"}
	status, err := auth.ExecuteTool(ctx, "auth_status", args)
	require.NoError(t, err)
	require.False(t, status.IsError, resultText(status))
	require.Contains(t, resultText(status), `"name":"public-agents/slack"`)
	logout, err := auth.ExecuteTool(ctx, "auth_logout", args)
	require.NoError(t, err)
	require.False(t, logout.IsError, resultText(logout))
	for key, want := range map[string]bool{"slack": true, platformSlack: false} {
		authenticated, err := a.authStore.IsAuthenticated(ctx, session, key)
		require.NoError(t, err)
		assert.Equal(t, want, authenticated, key)
	}
}

func (s *selectorCapabilityStore) GetAll(ctx context.Context, sessionID string) (map[string]*oauthstore.Capabilities, error) {
	s.reads++
	caps, err := s.CapabilityStore.GetAll(ctx, sessionID)
	if s.afterRead != nil {
		s.afterRead()
	}
	return caps, err
}

func TestPlatformServerSelectorKeepsInFlightCandidates(t *testing.T) {
	a := platformSelectorAggregator(t)
	a.config.ServerReadyWait = time.Second
	cache := oauthstore.NewInMemoryCapabilityStore(time.Hour)
	t.Cleanup(cache.Stop)
	store := &selectorCapabilityStore{CapabilityStore: cache}
	a.capabilityStore = store
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"preset:full"})
	session := getSessionIDFromContext(ctx)
	for _, reg := range []ServerRegistration{
		{Name: platformSlack, ToolPrefix: "chat"},
		{Name: otherSlack, ToolPrefix: "messages"},
	} {
		require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
			ServerRegistration: reg,
			URL:                "http://127.0.0.1:1/mcp",
			AuthInfo:           &AuthInfo{Issuer: "https://idp.example.com"},
			AuthConfig:         &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth},
		}))
	}
	t.Cleanup(a.connects.begin(sessionServer{sessionID: session, server: platformSlack}))
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
	meta := registerPlatformSelectorMetaTools(t, a)

	result, err := NewAuthToolProvider(a).ExecuteTool(ctx, "auth_login", map[string]any{"server": "slack"})
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, resultText(result), "ambiguous")
	assert.Contains(t, resultText(result), platformSlack)
	assert.Contains(t, resultText(result), otherSlack)
	assert.Empty(t, challenges.challenged)
	assert.Equal(t, 1, store.reads, "the tool catalogue and pending servers use the same capability view")

	registerPlatformSelectorAuthServer(t, a, "slack")
	t.Cleanup(a.connects.begin(sessionServer{sessionID: session, server: "slack"}))
	result, err = meta.ExecuteTool(ctx, "list_tools", map[string]any{metatools.ArgResolveServer: "slack"})
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	assert.Equal(t, "slack", result.Meta[metatools.MetaKeyResolvedServer])
	assert.Empty(t, challenges.challenged)
}

func TestExactPlatformLoginUsesLegacyRetryState(t *testing.T) {
	a := platformSelectorAggregator(t)
	a.requestStates = testRequestStateSealer(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
	ctx := modernContext(api.WithSubject(t.Context(), "test-user"), urlElicitationCapabilities())
	request := mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: "core_auth_login", Arguments: map[string]any{"server": platformSlack},
	}}
	handle := a.urlElicitation()(func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return a.CallToolInternal(ctx, req.Params.Name, req.GetArguments())
	})

	result, err := handle(ctx, request)
	require.NoError(t, err)
	require.Equal(t, mcp.ResultTypeInputRequired, result.ResultType)
	state := openedState(t, a, ctx, request, result)
	require.Equal(t, "signIn", state.Kind, "an older replica accepts this state kind")
	require.Equal(t, platformSlack, state.SignIn.Server)
	require.Empty(t, state.SignIn.LoginTarget)
	require.Equal(t, result.InputRequests[signInInputKey].Elicitation.URL, state.SignIn.Link)
	require.Len(t, challenges.challenged, 1)
	require.Equal(t, platformSlack, challenges.challenged[0].ServerName)
}

func TestPlatformServerSelectorKeepsLocalPrecedenceWhenConnectFinishes(t *testing.T) {
	a := platformSelectorAggregator(t)
	a.config.ServerReadyWait = time.Second
	cache := oauthstore.NewInMemoryCapabilityStore(time.Hour)
	t.Cleanup(cache.Stop)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"preset:full"})
	session := getSessionIDFromContext(ctx)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "slack"},
		URL:                "http://127.0.0.1:1/mcp",
		AuthConfig:         &api.MCPServerAuth{ForwardToken: true},
	}))
	finish := a.connects.begin(sessionServer{sessionID: session, server: "slack"})
	t.Cleanup(finish)
	store := &selectorCapabilityStore{CapabilityStore: cache}
	store.afterRead = func() {
		store.afterRead = nil
		require.NoError(t, cache.Set(ctx, session, "slack", &oauthstore.Capabilities{
			Tools: []mcp.Tool{mcp.NewTool("channels")},
		}))
		finish()
	}
	a.capabilityStore = store
	meta := registerPlatformSelectorMetaTools(t, a)

	result, err := meta.ExecuteTool(ctx, "list_tools", map[string]any{metatools.ArgResolveServer: "slack"})
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	assert.Equal(t, "slack", result.Meta[metatools.MetaKeyResolvedServer])
	assert.Equal(t, 1, store.reads)
}

func TestPlatformResourceReadChecksToolsAfterReconnect(t *testing.T) {
	t.Run("refresh reconnects", func(t *testing.T) { testPlatformResourceReadAfterReconnect(t, true) })
	t.Run("read reconnects", func(t *testing.T) { testPlatformResourceReadAfterReconnect(t, false) })
}

func TestFullKeyResourceDispatchDiscoversPrincipalToolsOnFirstRequest(t *testing.T) {
	const key = "org-bumblebee/beekeeper"
	const uri = "bees://guide"
	for _, tool := range []string{"get_resource", "describe_resource"} {
		t.Run(tool, func(t *testing.T) {
			backend := mcpgoserver.NewMCPServer("beekeeper", "1")
			backend.AddTool(mcp.NewTool("offer_task"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("offered"), nil
			})
			backend.AddResource(mcp.NewResource(uri, "Beekeeper guide"), func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				return []mcp.ResourceContents{mcp.TextResourceContents{URI: uri, Text: "Notes for beekeepers"}}, nil
			})
			protected := serveBeekeeperBackend(t, backend, false, []string{principalBearer})
			usePrincipals(t, &tokenPrincipals{audiences: listing(protected.URL)})
			a := newPrincipalAudienceAggregator(t, protected.URL)
			meta := registerPlatformSelectorMetaTools(t, a)
			ctx := toolset.ContextWithBound(principalContext(), []string{"tool:" + beekeeperTool})
			require.Empty(t, protected.received(), "the principal has no connection before its first resource request")

			result, err := meta.ExecuteTool(ctx, tool, map[string]any{"uri": uri, "server": key})
			require.NoError(t, err)
			require.False(t, result.IsError, resultText(result))
			if tool == "get_resource" {
				assert.Equal(t, "Notes for beekeepers", resultText(result))
				assert.Equal(t, key, result.Meta[metatools.MetaKeyResolvedServer])
				requireOnlyThePrincipalsToken(t, protected, mcp.MethodResourcesRead)
			} else {
				assert.Contains(t, resultText(result), "Beekeeper guide")
				assert.Contains(t, resultText(result), key)
				requireOnlyThePrincipalsToken(t, protected, mcp.MethodResourcesList)
				assert.Empty(t, protected.received()[string(mcp.MethodResourcesRead)])
			}
		})
	}
}

func testPlatformResourceReadAfterReconnect(t *testing.T, refresh bool) {
	t.Helper()
	a := platformSelectorAggregator(t)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"server:" + platformSlack})
	var reads atomic.Int32
	newBackend := func(hasTools bool) *mcpgoserver.StreamableHTTPServer {
		backend := mcpgoserver.NewMCPServer("slack", "1", mcpgoserver.WithResourceCapabilities(false, false))
		backend.AddResource(mcp.NewResource("slack://guide", "guide"), func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			reads.Add(1)
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: "Slack guide"}}, nil
		})
		if hasTools {
			backend.AddTool(mcp.NewTool("read"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("Slack guide"), nil
			})
		}
		return mcpgoserver.NewStreamableHTTPServer(backend,
			mcpgoserver.WithStateful(true),
			mcpgoserver.WithStreamableHTTPProtocolVersions(mcp.LATEST_LEGACY_PROTOCOL_VERSION),
		)
	}
	var backend atomic.Pointer[mcpgoserver.StreamableHTTPServer]
	backend.Store(newBackend(false))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend.Load().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	client := internalmcp.NewStreamableHTTPClientWithHeaders(server.URL, nil)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: platformSlack}, client))
	require.Nil(t, client.ServerCapabilities().Tools)
	registerApprovals(t, map[string]*api.MCPServerApproval{platformSlack: {Rule: toolapproval.ApprovalBlock}})
	meta := registerPlatformSelectorMetaTools(t, a)
	args := map[string]any{"uri": "slack://guide", "server": "slack"}

	exactRead, err := meta.ExecuteTool(ctx, "get_resource", map[string]any{"uri": "slack://guide", "server": platformSlack})
	require.NoError(t, err)
	require.True(t, exactRead.IsError, resultText(exactRead))
	assert.Contains(t, resultText(exactRead), "outside the toolset")
	assert.Zero(t, reads.Load())

	result, err := meta.ExecuteTool(ctx, "get_resource", args)
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	require.Equal(t, "Slack guide", resultText(result))
	require.EqualValues(t, 1, reads.Load())

	backend.Store(newBackend(true))
	if refresh {
		a.refreshNonOAuthCapabilities(platformSlack, refreshByPoll)
	}
	result, err = meta.ExecuteTool(ctx, "get_resource", args)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, resultText(result), "outside the toolset")
	require.NotNil(t, client.ServerCapabilities().Tools, "the session recovered with the replacement backend")
	assert.EqualValues(t, 1, reads.Load())
}

func TestPlatformLoginKeepsShadowingConnectorPrivate(t *testing.T) {
	a := platformSelectorAggregator(t)
	const musterNamespace = "muster-system"
	const hidden = "private-connector"
	useVisibility(t, api.ServersOfNamespacesVisible(musterNamespace, []string{"public-agents"}))
	definitions := []api.MCPServerInfo{{Name: hidden, Namespace: musterNamespace, ToolPrefix: "slack"}}
	conflict := api.ValidateNotShadowed(t.Context(), "public-agents", "slack", "", musterNamespace,
		func(context.Context) ([]api.MCPServerInfo, error) { return definitions, nil })
	require.ErrorIs(t, conflict, api.ErrShadowedServer)
	require.ErrorContains(t, conflict, hidden)
	require.ErrorContains(t, conflict, musterNamespace)
	previous := api.GetMCPServerManager()
	t.Cleanup(func() { api.RegisterMCPServerManager(previous) })
	auth := NewAuthToolProvider(a)
	args := map[string]any{"server": "slack"}
	unavailable := api.MCPServerInfo{Name: "slack", Namespace: "public-agents", Key: platformSlack, State: string(api.StateStarting)}
	api.RegisterMCPServerManager(&stubMCPServerManager{servers: map[string]api.MCPServerInfo{platformSlack: unavailable}})
	ordinary, err := auth.ExecuteTool(testSessionCtx(), "auth_login", args)
	require.NoError(t, err)
	require.True(t, ordinary.IsError)
	assert.Equal(t, "Cannot sign in to '"+platformSlack+"': the server's sign-in is not ready: muster has not connected to it yet", resultText(ordinary))

	unavailable.Error = conflict.Error()
	unavailable.State = string(api.StateFailed)
	api.RegisterMCPServerManager(&stubMCPServerManager{servers: map[string]api.MCPServerInfo{
		hidden: definitions[0], platformSlack: unavailable,
	}})
	shadowed, err := auth.ExecuteTool(testSessionCtx(), "auth_login", args)
	require.NoError(t, err)
	require.True(t, shadowed.IsError)
	assert.Equal(t, resultText(ordinary), resultText(shadowed))
	assert.NotContains(t, resultText(shadowed), hidden)
	assert.NotContains(t, resultText(shadowed), musterNamespace)
}

func TestPlatformLoginChecksPresetLabelExclusionsBeforeSignIn(t *testing.T) {
	a := platformSelectorAggregator(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"preset:slack-sign-in"})
	presets, err := toolset.NewRegistry(toolset.PresetsConfig{
		"slack-sign-in": {
			Include: []toolset.Rule{{Pattern: "x_slack_*"}},
			Exclude: []toolset.Rule{{Label: "unsafe"}},
		},
	})
	require.NoError(t, err)
	registerPlatformSelectorMetaTools(t, a, metatools.WithPresets(presets), metatools.WithServerLabels(metatools.MCPServerLabels))
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	previous := api.GetMCPServerManager()
	api.RegisterMCPServerManager(&stubMCPServerManager{err: errors.New("definition store unavailable")})
	t.Cleanup(func() {
		api.RegisterMCPServerManager(previous)
		api.RegisterOAuthHandler(nil)
	})
	args := map[string]any{"server": platformSlack}

	result, err := NewAuthToolProvider(a).ExecuteTool(ctx, "auth_login", args)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, resultText(result), "not found")
	assert.Empty(t, challenges.challenged)

	api.RegisterMCPServerManager(&stubMCPServerManager{servers: map[string]api.MCPServerInfo{
		platformSlack: {Name: "slack", Key: platformSlack},
	}})
	result, err = NewAuthToolProvider(a).ExecuteTool(ctx, "auth_login", args)
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	require.Len(t, challenges.challenged, 1)
	assert.Equal(t, platformSlack, challenges.challenged[0].ServerName)
}
