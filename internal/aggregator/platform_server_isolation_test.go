package aggregator

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/toolset"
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

func TestAmbiguousPlatformSelectorDoesNotAdoptHeldGrant(t *testing.T) {
	a := platformSelectorAggregator(t)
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
	scoped := toolset.ContextWithBound(ctx, []string{"server:" + platformSlack, "server:" + otherSlack, "tool:core_auth_login"})

	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"call_tool", map[string]any{"name": "core_auth_login", "arguments": map[string]any{"server": "slack"}}},
		{"get_resource", map[string]any{"uri": "slack://guide", "server": "slack"}},
	} {
		result, err := meta.ExecuteTool(scoped, call.tool, call.args)
		require.NoError(t, err)
		assert.Contains(t, resultText(result), "ambiguous")
		assert.Contains(t, resultText(result), platformSlack)
		assert.Contains(t, resultText(result), otherSlack)
		require.Empty(t, backend.received(), "refusal does not reach the backend")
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
