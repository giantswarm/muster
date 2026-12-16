package aggregator

import (
	"context"
	"errors"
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

func TestPlatformServerSelectorPrefersAnUnregisteredLocalDefinition(t *testing.T) {
	a := platformSelectorAggregator(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	previous := api.GetMCPServerManager()
	api.RegisterMCPServerManager(&stubMCPServerManager{servers: map[string]api.MCPServerInfo{
		"slack": {Name: "slack", Auth: &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth}},
	}})
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() {
		api.RegisterMCPServerManager(previous)
		api.RegisterOAuthHandler(nil)
	})

	login, err := NewAuthToolProvider(a).ExecuteTool(testSessionCtx(), "auth_login", map[string]any{"server": "slack"})
	require.NoError(t, err)
	require.True(t, login.IsError)
	assert.Contains(t, resultText(login), "Cannot sign in to 'slack': the server's sign-in is not ready")
	assert.Empty(t, challenges.challenged)
}

func TestScopedResourceReadRefusesAServerWithOnlyBlockedTools(t *testing.T) {
	a := platformSelectorAggregator(t)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"server:" + platformSlack})
	client := &selectorResourceClient{mockMCPClient: mockMCPClient{
		tools:     []mcp.Tool{{Name: "read"}},
		resources: []mcp.Resource{{URI: "slack://guide", Name: "guide"}},
	}}
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: platformSlack}, client))
	registerApprovals(t, map[string]*api.MCPServerApproval{
		platformSlack: {Rule: toolapproval.ApprovalBlock},
	})
	meta := registerPlatformSelectorMetaTools(t, a)
	listed, err := meta.ExecuteTool(ctx, "list_tools", nil)
	require.NoError(t, err)
	require.False(t, listed.IsError)
	assert.NotContains(t, resultText(listed), "x_slack_read")

	result, err := meta.ExecuteTool(ctx, "get_resource", map[string]any{"uri": "slack://guide", "server": "slack"})
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, resultText(result), "outside the toolset")
	assert.Zero(t, client.reads)
}

func TestScopedResourceReadChecksPresetLabelExclusions(t *testing.T) {
	a := platformSelectorAggregator(t)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"preset:slack-resources"})
	client := &selectorResourceClient{mockMCPClient: mockMCPClient{
		resources: []mcp.Resource{{URI: "slack://guide", Name: "guide"}},
	}}
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: platformSlack}, client))
	const chat = "public-agents/chat"
	toolAndResource := &selectorResourceClient{mockMCPClient: mockMCPClient{
		tools:     []mcp.Tool{{Name: "read"}},
		resources: []mcp.Resource{{URI: "slack://guide", Name: "guide"}},
	}}
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: chat}, toolAndResource))
	presets, err := toolset.NewRegistry(toolset.PresetsConfig{
		"slack-resources": {
			Include: []toolset.Rule{{Server: platformSlack}, {Server: chat}},
			Exclude: []toolset.Rule{{Label: "unsafe"}},
		},
	})
	require.NoError(t, err)
	meta := registerPlatformSelectorMetaTools(t, a, metatools.WithPresets(presets), metatools.WithServerLabels(metatools.MCPServerLabels))
	previous := api.GetMCPServerManager()
	manager := &stubMCPServerManager{err: errors.New("definition store unavailable")}
	api.RegisterMCPServerManager(manager)
	t.Cleanup(func() { api.RegisterMCPServerManager(previous) })
	args := map[string]any{"uri": "slack://guide", "server": platformSlack}

	result, err := meta.ExecuteTool(ctx, "get_resource", args)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, resultText(result), "outside the toolset")
	assert.Zero(t, client.reads)
	args["server"] = chat
	result, err = meta.ExecuteTool(ctx, "get_resource", args)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, resultText(result), "outside the toolset")
	assert.Zero(t, toolAndResource.reads)

	api.RegisterMCPServerManager(&stubMCPServerManager{servers: map[string]api.MCPServerInfo{
		platformSlack: {Name: "slack", Key: platformSlack},
	}})
	args["server"] = "slack"
	result, err = meta.ExecuteTool(ctx, "get_resource", args)
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	assert.Equal(t, "the Slack guide", resultText(result))
}

func TestPlatformServerSelectorReadsAConnectorWithoutToolsCapability(t *testing.T) {
	a := platformSelectorAggregator(t)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"server:" + platformSlack})
	backend := mcpgoserver.NewMCPServer("slack", "1", mcpgoserver.WithResourceCapabilities(false, false))
	read := func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: "guide from a resource-only connector"}}, nil
	}
	backend.AddResource(mcp.NewResource("slack://guide", "guide"), read)
	httpServer := httptest.NewServer(mcpgoserver.NewStreamableHTTPServer(backend))
	t.Cleanup(httpServer.Close)
	client := internalmcp.NewStreamableHTTPClientWithHeaders(httpServer.URL+"/mcp", nil)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, a.registry.Register(ctx, ServerRegistration{Name: platformSlack}, client))
	require.Nil(t, client.ServerCapabilities().Tools)
	require.NotNil(t, client.ServerCapabilities().Resources)
	meta := registerPlatformSelectorMetaTools(t, a)

	result, err := meta.ExecuteTool(ctx, "get_resource", map[string]any{"uri": "slack://guide", "server": "slack"})
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	assert.Equal(t, "guide from a resource-only connector", resultText(result))
	assert.Equal(t, platformSlack, result.Meta[metatools.MetaKeyResolvedServer])

	backend.AddResource(mcp.NewResource("slack://updated", "updated guide"), read)
	a.refreshNonOAuthCapabilities(platformSlack, refreshByPoll)
	result, err = meta.ExecuteTool(ctx, "get_resource", map[string]any{"uri": "slack://updated", "server": "slack"})
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	assert.Equal(t, "guide from a resource-only connector", resultText(result))
}

type selectorAuthStore struct {
	oauthstore.SessionAuthStore
	reads atomic.Int32
}

func (s *selectorAuthStore) IsAuthenticated(ctx context.Context, session, server string) (bool, error) {
	s.reads.Add(1)
	return s.SessionAuthStore.IsAuthenticated(ctx, session, server)
}

func TestAmbiguousPlatformSelectorDoesNotAdoptHeldGrant(t *testing.T) {
	a := platformSelectorAggregator(t)
	authStore := &selectorAuthStore{SessionAuthStore: a.authStore}
	a.authStore = authStore
	backend := newBeekeeperBackendAccepting(t, false, []string{"Bearer " + subjectGrantToken}, mcp.NewTool("channels"))
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: platformSlack},
		URL:                backend.URL,
		AuthInfo:           &AuthInfo{Issuer: subjectGrantIssuerURL, Scope: "repo"},
		AuthConfig: &api.MCPServerAuth{
			Type: api.MCPServerAuthTypeOAuth,
			AuthorizationServer: &api.MCPServerAuthAuthorizationServer{
				Issuer: subjectGrantIssuerURL, GrantScope: api.GrantScopeSubject,
			},
		},
	}))
	registerPlatformSelectorAuthServer(t, a, otherSlack)
	handler := newSubjectGrantMockHandler()
	ctx := testSessionCtx()
	handler.grant(getUserSubjectFromContext(ctx), api.ServerIssuerKey(platformSlack, subjectGrantIssuerURL), subjectGrantToken)
	api.RegisterOAuthHandler(handler)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
	meta := registerPlatformSelectorMetaTools(t, a)
	scoped := toolset.ContextWithBound(ctx, []string{"server:" + platformSlack, "server:" + otherSlack, "tool:core_auth_login", "tool:core_auth_status"})

	for _, scope := range []struct {
		name      string
		selectors []string
	}{
		{"exact", []string{"server:" + platformSlack, "server:" + otherSlack, "tool:core_auth_login", "tool:core_auth_status"}},
		{"pattern", []string{"preset:full"}},
	} {
		t.Run(scope.name, func(t *testing.T) {
			ctx := toolset.ContextWithBound(ctx, scope.selectors)
			for _, call := range []struct {
				tool string
				args map[string]any
			}{
				{"call_tool", map[string]any{"name": "core_auth_login", "arguments": map[string]any{"server": "slack"}}},
				{"call_tool", map[string]any{"name": "core_auth_status", "arguments": map[string]any{"server": "slack", "auth_urls": true}}},
				{"get_resource", map[string]any{"uri": "slack://guide", "server": "slack"}},
			} {
				result, err := meta.ExecuteTool(ctx, call.tool, call.args)
				require.NoError(t, err)
				assert.Contains(t, resultText(result), "ambiguous")
				assert.Contains(t, resultText(result), platformSlack)
				assert.Contains(t, resultText(result), otherSlack)
				require.Empty(t, backend.received(), "refusal does not reach the backend")
				assert.Zero(t, authStore.reads.Load(), "refusal uses the cached catalogue")
			}
		})
	}
	connected, err := a.authStore.IsAuthenticated(ctx, getSessionIDFromContext(ctx), platformSlack)
	require.NoError(t, err)
	assert.False(t, connected)

	// A regular tool listing adopts the same held grant and opens a
	// connection, proving the refused lookup could otherwise have done so.
	a.ListToolsForContext(scoped)
	received := backend.received()
	assert.NotZero(t, len(received[string(mcp.MethodInitialize)])+len(received[string(mcp.MethodServerDiscover)]))
}

func TestAmbiguousPlatformSelectorPreservesFamilyRoutes(t *testing.T) {
	a := platformSelectorAggregator(t)
	cache := oauthstore.NewInMemoryCapabilityStore(time.Hour)
	t.Cleanup(cache.Stop)
	a.capabilityStore = cache
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	registerPlatformSelectorAuthServer(t, a, otherSlack)
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "k8s", Family: &api.MCPServerFamily{Name: "kubernetes", InstanceArg: "cluster"}},
		URL:                "https://k8s.example.com",
		AuthConfig:         &api.MCPServerAuth{ForwardToken: true},
	}))
	current := sessionContext("fresh", "alice")
	older := sessionContext("older", "bob")
	getServerInfo(t, a.registry, "k8s").MarkRolled()
	require.NoError(t, cache.Set(current, "fresh", "k8s", &oauthstore.Capabilities{Tools: []mcp.Tool{mcp.NewTool("pods")}}))
	require.NoError(t, cache.Set(older, "older", "k8s", &oauthstore.Capabilities{
		Tools:    []mcp.Tool{mcp.NewTool("pods", mcp.WithString("cluster"))},
		ListedAt: time.Now().Add(-time.Hour),
	}))
	a.ListToolsForContext(current)
	const familyTool = "x_kubernetes_pods"
	require.Equal(t, "cluster", a.registry.FamilyInstanceArgFor(familyTool))
	meta := registerPlatformSelectorMetaTools(t, a)
	older = toolset.ContextWithBound(older, []string{"preset:full"})

	result, err := meta.ExecuteTool(older, "get_resource", map[string]any{"uri": "slack://guide", "server": "slack"})
	require.NoError(t, err)
	assert.Contains(t, resultText(result), "ambiguous")
	assert.Equal(t, "cluster", a.registry.FamilyInstanceArgFor(familyTool))
}

func TestExactAuthLogoutDoesNotFollowAPlatformAlias(t *testing.T) {
	a := platformSelectorAggregator(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	registerPlatformSelectorAuthServer(t, a, "slack")
	ctx := testSessionCtx()
	session := getSessionIDFromContext(ctx)
	require.NoError(t, a.authStore.MarkAuthenticated(ctx, session, platformSlack))
	auth := NewAuthToolProvider(a)

	status, err := auth.ExecuteTool(ctx, "auth_status", map[string]any{"server": "slack"})
	require.NoError(t, err)
	require.False(t, status.IsError)
	assert.Contains(t, resultText(status), `"name":"slack"`)
	require.NoError(t, a.registry.Deregister("slack"))

	logout, err := auth.ExecuteTool(ctx, "auth_logout", map[string]any{"server": "slack", api.ExactAuthServerArg: true})
	require.NoError(t, err)
	require.True(t, logout.IsError)
	assert.Contains(t, resultText(logout), "not found")
	connected, err := a.authStore.IsAuthenticated(ctx, session, platformSlack)
	require.NoError(t, err)
	assert.True(t, connected)
}

func TestFullKeyLogoutWithToolOnlyScope(t *testing.T) {
	a := platformSelectorAggregator(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	meta := registerPlatformSelectorMetaTools(t, a)
	ctx := toolset.ContextWithBound(testSessionCtx(), []string{"tool:core_auth_logout"})
	session := getSessionIDFromContext(ctx)
	require.NoError(t, a.authStore.MarkAuthenticated(ctx, session, platformSlack))

	result, err := meta.ExecuteTool(ctx, "call_tool", map[string]any{
		"name": "core_auth_logout", "arguments": map[string]any{"server": platformSlack},
	})
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	authenticated, err := a.authStore.IsAuthenticated(ctx, session, platformSlack)
	require.NoError(t, err)
	assert.False(t, authenticated)
}

func TestAuthLoginRetryKeepsTheElicitedPlatformTarget(t *testing.T) {
	a := platformSelectorAggregator(t)
	a.requestStates = testRequestStateSealer(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
	ctx := modernContext(api.WithSubject(t.Context(), "test-user"), urlElicitationCapabilities())
	request := mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: "core_auth_login", Arguments: map[string]any{"server": "slack"},
	}}
	handle := a.urlElicitation()(func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return a.CallToolInternal(ctx, req.Params.Name, req.GetArguments())
	})
	first, err := handle(ctx, request)
	require.NoError(t, err)
	require.Equal(t, mcp.ResultTypeInputRequired, first.ResultType)
	state := openedState(t, a, ctx, request, first)
	require.Equal(t, "serverSignIn", state.Kind, "a replica that only accepts signIn cannot continue this retry")
	require.Equal(t, platformSlack, state.SignIn.LoginTarget)
	require.Len(t, challenges.challenged, 1)
	require.Equal(t, platformSlack, challenges.challenged[0].ServerName)

	registerPlatformSelectorAuthServer(t, a, "slack")
	require.NoError(t, a.authStore.MarkAuthenticated(ctx, getSessionIDFromContext(ctx), platformSlack))
	request.Params.RequestState = first.RequestState
	request.Params.InputResponses = mcp.InputResponses{
		signInInputKey: mcp.NewElicitationInputResponse(mcp.ElicitationResult{
			ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept},
		}),
	}
	retry, err := handle(ctx, request)
	require.NoError(t, err)
	require.False(t, retry.IsError)
	assert.Contains(t, mcpText(retry), platformSlack)
	assert.Len(t, challenges.challenged, 1, "the retry stays on the server the person signed in to")
}

func TestPlatformServerSelectorElicitationNamesTheConnectorAndProviderApp(t *testing.T) {
	f := newGrantAppFixture(t, grantAppSetup{})
	useVisibility(t, api.AllServersVisible())
	api.RegisterPlatformNamespaces([]string{"public-agents"})
	t.Cleanup(func() { api.RegisterPlatformNamespaces(nil) })
	f.agg.requestStates = testRequestStateSealer(t)
	require.NoError(t, f.agg.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: platformSlack, Namespace: "public-agents"},
		URL:                f.backend.URL,
		AuthConfig:         &api.MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: workspacesApp},
	}))
	ctx := modernContext(api.WithSubject(t.Context(), "alice"), urlElicitationCapabilities())
	request := mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: "core_auth_login", Arguments: map[string]any{"server": "slack"},
	}}
	handle := f.agg.urlElicitation()(func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return f.agg.CallToolInternal(ctx, req.Params.Name, req.GetArguments())
	})

	result, err := handle(ctx, request)
	require.NoError(t, err)
	require.Equal(t, mcp.ResultTypeInputRequired, result.ResultType, mcpText(result))
	signIn := result.InputRequests[signInInputKey].Elicitation
	require.NotNil(t, signIn)
	assert.Contains(t, signIn.Message, platformSlack)
	assert.Contains(t, signIn.Message, workspacesApp)
	require.Len(t, f.handler.challenges, 1)
	assert.Equal(t, appFlow(workspacesApp), f.handler.challenges[0].ServerName)
}

func TestPreUpgradeLoginRetryKeepsTheOriginalExactKey(t *testing.T) {
	a := platformSelectorAggregator(t)
	a.requestStates = testRequestStateSealer(t)
	registerPlatformSelectorAuthServer(t, a, platformSlack)
	challenges := &challengeMockOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(challenges)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
	meta := registerPlatformSelectorMetaTools(t, a)
	ctx := modernContext(api.WithSubject(t.Context(), "test-user"), urlElicitationCapabilities())
	require.NoError(t, a.authStore.MarkAuthenticated(ctx, getSessionIDFromContext(ctx), "slack"))
	for _, req := range []mcp.CallToolRequest{
		{Params: mcp.CallToolParams{Name: "core_auth_login", Arguments: map[string]any{"server": "slack"}}},
		{Params: mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{
			"name": "core_auth_login", "arguments": map[string]any{"server": "slack"},
		}}},
	} {
		req.Params.RequestState = sealedFor(t, a, ctx, req, sealedRequestState{
			Kind: stateKindSignIn, SignIn: &signInRequestState{Server: "slack", Link: testAuthURL},
		})
		req.Params.InputResponses = mcp.InputResponses{
			signInInputKey: mcp.NewElicitationInputResponse(mcp.ElicitationResult{
				ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept},
			}),
		}
		handler := a.urlElicitation()(func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if req.Params.Name == "call_tool" {
				result, err := meta.ExecuteTool(ctx, req.Params.Name, req.GetArguments())
				return convertToMCPResult(result), err
			}
			return a.CallToolInternal(ctx, req.Params.Name, req.GetArguments())
		})
		result, err := handler(ctx, req)
		require.NoError(t, err)
		assert.Contains(t, mcpText(result), "Server 'slack' not found")
		assert.Empty(t, challenges.challenged)
	}
}
