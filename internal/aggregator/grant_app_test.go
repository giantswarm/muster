package aggregator

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

const (
	workspacesApp       = "my-workspaces-app"
	workspacesAppIssuer = "https://github.com/apps/my-workspaces-app"
	aliceBearer         = "Bearer ghu-alice"
	aliceSession        = "alice-session"
	bobSession          = "bob-session"
)

// countingGrantHandler is an appGrantHandler that counts the reads of
// people's grants.
type countingGrantHandler struct {
	*appGrantHandler
	reads atomic.Int32
}

func (h *countingGrantHandler) GetFullTokenByIssuerForUser(sessionID, userID, issuer string) *api.OAuthToken {
	h.reads.Add(1)
	return h.appGrantHandler.GetFullTokenByIssuerForUser(sessionID, userID, issuer)
}

// grantAppFixture is org-bumblebee/beekeeper, a server for the organization
// principal that people reach with their grant of my-workspaces-app, behind a
// backend that accepts the principal's token and alice's grant.
type grantAppFixture struct {
	agg        *AggregatorServer
	backend    *beekeeperBackend
	principals *tokenPrincipals
	handler    *countingGrantHandler
}

// grantAppSetup is what a test varies: the App the server names, the
// serverURLs of the App (the backend's URL when nil) and the URLs listed for
// the principal's audience (the backend's when nil).
type grantAppSetup struct {
	app        string
	serverURLs func(backendURL string) []string
	audience   func(backendURL string) []config.PrincipalAudienceConfig
}

func newGrantAppFixture(t *testing.T, setup grantAppSetup) *grantAppFixture {
	t.Helper()
	backend := newBeekeeperBackendAccepting(t, false, []string{principalBearer, aliceBearer}, mcp.NewTool("offer_task"))
	audiences := listing(backend.URL)
	if setup.audience != nil {
		audiences = setup.audience(backend.URL)
	}
	principals := &tokenPrincipals{audiences: audiences}
	usePrincipals(t, principals)
	useGate(t, &recordingGate{})

	handler := &countingGrantHandler{appGrantHandler: newAppGrantHandler()}
	api.RegisterOAuthHandler(handler)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })

	serverURLs := []string{backend.URL}
	if setup.serverURLs != nil {
		serverURLs = setup.serverURLs(backend.URL)
	}
	apps := []config.ProviderAppConfig{{Name: workspacesApp, Issuer: workspacesAppIssuer, ServerURLs: serverURLs}}
	api.RegisterGrantAppListing(func(app, serverURL string) bool { return config.ProviderAppServerURLListed(apps, app, serverURL) })
	t.Cleanup(func() { api.RegisterGrantAppListing(nil) })
	set, err := newProviderAppSet(apps, "muster")
	require.NoError(t, err)

	app := setup.app
	if app == "" {
		app = workspacesApp
	}
	a := newTestAggregatorWithPool(t)
	a.ssoTracker = newSSOTracker()
	a.providerApps = set
	a.config.OAuthServer = OAuthServerConfig{
		Enabled: true,
		Config:  config.OAuthServerConfig{Provider: "dex", Dex: config.DexConfig{IssuerURL: "https://dex.example.com"}},
	}
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "org-bumblebee/beekeeper", Namespace: "org-bumblebee"},
		URL:                backend.URL,
		AuthConfig:         &api.MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: app},
	}))
	t.Cleanup(a.connPool.DrainAll)
	return &grantAppFixture{agg: a, backend: backend, principals: principals, handler: handler}
}

// grant files sub's grant of the App with the access token access.
func (f *grantAppFixture) grant(sub, access string) {
	f.handler.grants[sub+"|"+workspacesAppIssuer] = &api.OAuthToken{AccessToken: access, Issuer: workspacesAppIssuer}
}

// authorizations returns every Authorization the backend received, in the
// order the requests arrived.
func (f *grantAppFixture) authorizations() []string {
	return f.backend.receivedInOrder()
}

func resultTexts(result *mcp.CallToolResult) string {
	var parts []string
	for _, c := range result.Content {
		if t, ok := c.(mcp.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// A person who holds a grant of the App reaches the server on a connection
// of their own, with the grant's access token on every request from the
// handshake on and no Dex token of theirs; the principal's token is neither
// obtained nor sent for them. The principal keeps its own connection and
// token, and a person without the grant gets nothing of either.
func TestGrantAppReachesAPersonWithTheirOwnGrant(t *testing.T) {
	f := newGrantAppFixture(t, grantAppSetup{})
	f.grant("alice", "ghu-alice")
	alice := sessionContext(aliceSession, "alice")

	result, err := f.agg.CallToolInternal(alice, beekeeperTool, nil)
	require.NoError(t, err)
	assert.False(t, result.IsError, resultTexts(result))
	assert.Equal(t, "offered", resultTexts(result))

	received := f.backend.received()
	require.NotEmpty(t, received[string(mcp.MethodServerDiscover)], "the handshake carries the grant: %v", received)
	require.NotEmpty(t, received[string(mcp.MethodToolsList)])
	require.NotEmpty(t, received[string(mcp.MethodToolsCall)])
	for _, authorization := range f.authorizations() {
		require.Equal(t, aliceBearer, authorization, "every request carries alice's grant")
	}
	require.Empty(t, f.principals.requests(), "no principal token is obtained for a person")
	_, pooled := f.agg.connPool.Get(aliceSession, "org-bumblebee/beekeeper")
	require.True(t, pooled, "the connection is alice's session's")
	_, pooled = f.agg.connPool.Get(bumblebeePrincipal.SessionID(), "org-bumblebee/beekeeper")
	require.False(t, pooled, "the principal's session holds no connection of alice's")

	// The principal reaches the server with its own token, on its own
	// connection, as before.
	before := len(f.authorizations())
	result, err = f.agg.CallToolInternal(principalContext(), beekeeperTool, nil)
	require.NoError(t, err)
	assert.Equal(t, "offered", resultTexts(result))
	for _, authorization := range f.authorizations()[before:] {
		require.NotEqual(t, aliceBearer, authorization, "the principal's connection never carries alice's grant")
	}
	require.Contains(t, f.authorizations(), principalBearer)

	// bob holds no grant: alice's connection is not his, and nothing is sent
	// for him.
	before = len(f.authorizations())
	result, err = f.agg.CallToolInternal(sessionContext(bobSession, "bob"), beekeeperTool, nil)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Len(t, f.authorizations(), before, "nothing reaches the server for bob")
	_, pooled = f.agg.connPool.Get(bobSession, "org-bumblebee/beekeeper")
	require.False(t, pooled)
}

// A person without the grant is answered auth_required with the App's
// sign-in, as a grant_required answer is, and the sign-in is listed as one
// the person's session awaits. Once the person granted the App, the next call
// connects the server: no restart, no sign-in of the server's own.
func TestGrantAppAsksAPersonWithoutTheGrantForTheAppsSignIn(t *testing.T) {
	f := newGrantAppFixture(t, grantAppSetup{})
	alice := sessionContext(aliceSession, "alice")

	awaiting := f.agg.ListServersRequiringAuth(alice)
	require.Len(t, awaiting, 1)
	assert.Equal(t, "org-bumblebee/beekeeper", awaiting[0].Name)
	assert.Equal(t, "core_auth_login", awaiting[0].AuthTool)
	assert.Equal(t, workspacesApp, awaiting[0].App)

	result, err := f.agg.CallToolInternal(alice, beekeeperTool, nil)
	require.NoError(t, err)
	require.True(t, result.IsError)
	structured, ok := result.StructuredContent.(map[string]any)
	require.True(t, ok, "structured: %#v", result.StructuredContent)
	assert.Equal(t, "auth_required", structured["status"])
	assert.Equal(t, "org-bumblebee/beekeeper", structured["server"])
	assert.Equal(t, workspacesApp, structured["app"])
	assert.Equal(t, "https://muster.example.com/oauth/proxy/start?for=app:"+workspacesApp, structured["authUrl"])
	require.Len(t, f.handler.challenges, 1)
	assert.Equal(t, "app:"+workspacesApp, f.handler.challenges[0].ServerName, "the sign-in is the App's")
	assert.Equal(t, workspacesAppIssuer, f.handler.challenges[0].Issuer)
	require.Empty(t, f.backend.received(), "nothing reaches the server without the grant")

	// A second call is answered with the same pending sign-in.
	_, err = f.agg.CallToolInternal(alice, beekeeperTool, nil)
	require.NoError(t, err)
	require.Len(t, f.handler.challenges, 1)

	f.grant("alice", "ghu-alice")
	f.agg.pendingSignIns.forget(aliceSession, "app:"+workspacesApp) // the App's callback does this
	f.agg.onProviderAppGranted("alice", workspacesApp)

	result, err = f.agg.CallToolInternal(alice, beekeeperTool, nil)
	require.NoError(t, err)
	assert.Equal(t, "offered", resultTexts(result))
	assert.Empty(t, f.agg.ListServersRequiringAuth(alice))
}

// The grant is read for every request, so a refreshed access token reaches
// the server on the connection opened with the previous one, and a dropped
// grant sends nothing.
func TestGrantAppReadsTheGrantForEveryRequest(t *testing.T) {
	f := newGrantAppFixture(t, grantAppSetup{})
	f.grant("alice", "ghu-alice")
	alice := sessionContext(aliceSession, "alice")

	_, err := f.agg.CallToolInternal(alice, beekeeperTool, nil)
	require.NoError(t, err)
	info, _ := f.agg.registry.GetServerInfo("org-bumblebee/beekeeper")
	client, err := f.agg.newGrantAppClient(alice, info)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Initialize(alice))

	f.grant("alice", "ghu-alice-refreshed")
	_, _ = client.ListTools(alice)
	all := f.authorizations()
	assert.Equal(t, "Bearer ghu-alice-refreshed", all[len(all)-1], "the refreshed token is sent")

	delete(f.handler.grants, "alice|"+workspacesAppIssuer)
	lists := len(f.backend.received()[string(mcp.MethodToolsList)])
	_, err = client.ListTools(alice)
	require.Error(t, err)
	require.Len(t, f.backend.received()[string(mcp.MethodToolsList)], lists, "nothing is sent without the grant")
}

// A server whose grantApp the platform does not list for its URL, or that
// names an App muster does not keep, is refused to every person before any
// grant is read or anything is sent; so is one whose principalAudience is off
// the list. The principal's path is unchanged by grantApp.
func TestGrantAppOffTheListIsRefusedBeforeAnyGrantIsRead(t *testing.T) {
	tests := map[string]struct {
		setup grantAppSetup
		want  func(backendURL string) string
	}{
		"a URL the App does not list": {
			setup: grantAppSetup{serverURLs: func(string) []string { return []string{beekeeperURL} }},
			want: func(url string) string {
				return fmt.Sprintf(`grantApp "my-workspaces-app" may not be sent to %s: not in aggregator.providerApps[].serverURLs`, url)
			},
		},
		"an App muster does not keep": {
			setup: grantAppSetup{app: "gitlab"},
			want: func(url string) string {
				return fmt.Sprintf(`grantApp "gitlab" may not be sent to %s: not in aggregator.providerApps[].serverURLs`, url)
			},
		},
		"a principalAudience off the list": {
			setup: grantAppSetup{audience: func(string) []config.PrincipalAudienceConfig { return listing(beekeeperURL) }},
			want: func(url string) string {
				return fmt.Sprintf(`principalAudience "beekeeper" may not be sent to %s: not in aggregator.oauth.server.principalAudiences`, url)
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f := newGrantAppFixture(t, tt.setup)
			f.grant("alice", "ghu-alice")
			alice := sessionContext(aliceSession, "alice")
			want := tt.want(f.backend.URL)

			_, err := f.agg.CallToolInternal(alice, beekeeperTool, nil)
			require.EqualError(t, err, want)
			info, _ := f.agg.registry.GetServerInfo("org-bumblebee/beekeeper")
			_, err = f.agg.newSessionClient(alice, info, aliceSession, "alice", false)
			require.EqualError(t, err, want)
			_, err = f.agg.newGrantAppClient(alice, info)
			require.EqualError(t, err, want)
			f.agg.adoptSubjectGrants(alice, aliceSession, "alice")
			require.Empty(t, f.agg.ListServersRequiringAuth(alice), "no sign-in is offered")
			result := NewAuthToolProvider(f.agg).login(alice, aliceSession, "alice", "org-bumblebee/beekeeper", false, nil)
			require.True(t, result.IsError)
			assert.Equal(t, want, contentText(result))

			require.Zero(t, f.handler.reads.Load(), "no grant is read")
			require.Empty(t, f.handler.challenges, "no sign-in is started")
			require.Empty(t, f.backend.received(), "nothing reaches the server")
			_, pooled := f.agg.connPool.Get(aliceSession, "org-bumblebee/beekeeper")
			require.False(t, pooled)
		})
	}
}

// A person's status names the App whose grant reaches the server: awaiting
// it (core_auth_login), then connected.
func TestGrantAppAuthStatus(t *testing.T) {
	f := newGrantAppFixture(t, grantAppSetup{})
	alice := sessionContext(aliceSession, "alice")
	status := func() pkgoauth.ServerAuthStatus {
		servers := f.agg.sessionAuthStatus(alice).Servers
		require.Len(t, servers, 1)
		return servers[0]
	}

	awaiting := status()
	assert.Equal(t, "org-bumblebee/beekeeper", awaiting.Name)
	assert.Equal(t, pkgoauth.SessionServerStatusAuthRequired, awaiting.Status)
	assert.Equal(t, pkgoauth.ServerAuthKindGrant, awaiting.Kind)
	assert.Equal(t, api.GrantScopeSubject, awaiting.GrantScope)
	assert.Equal(t, workspacesApp, awaiting.App)
	assert.Equal(t, "core_auth_login", awaiting.AuthTool)
	assert.Equal(t, workspacesAppIssuer, awaiting.Issuer)

	f.grant("alice", "ghu-alice")
	connected := status()
	assert.Equal(t, pkgoauth.SessionServerStatusConnected, connected.Status, "the status connects with the grant, as a listing does")
	assert.Equal(t, workspacesApp, connected.App)
	assert.Empty(t, connected.AuthTool)
}

// core_auth_login for the server answers the App's sign-in, or connects with
// the grant the person holds; core_auth_logout for it drops the person's
// grant of the App, as for a subject-scoped issuer, and disconnects them.
func TestGrantAppLoginAndLogout(t *testing.T) {
	f := newGrantAppFixture(t, grantAppSetup{})
	alice := sessionContext(aliceSession, "alice")
	provider := NewAuthToolProvider(f.agg)

	result, err := provider.handleAuthLogin(alice, map[string]any{"server": "org-bumblebee/beekeeper"})
	require.NoError(t, err)
	assert.Equal(t, "https://muster.example.com/oauth/proxy/start?for=app:"+workspacesApp, challengeURL(result))

	f.grant("alice", "ghu-alice")
	result, err = provider.handleAuthLogin(alice, map[string]any{"server": "org-bumblebee/beekeeper"})
	require.NoError(t, err)
	require.False(t, result.IsError, contentText(result))
	assert.True(t, loginConnected(result), contentText(result))
	_, pooled := f.agg.connPool.Get(aliceSession, "org-bumblebee/beekeeper")
	require.True(t, pooled)

	result, err = provider.handleAuthLogout(alice, map[string]any{"server": "org-bumblebee/beekeeper"})
	require.NoError(t, err)
	require.False(t, result.IsError, contentText(result))
	assert.Equal(t, []string{workspacesAppIssuer}, f.handler.cleared, "the App's grant is dropped")
	_, pooled = f.agg.connPool.Get(aliceSession, "org-bumblebee/beekeeper")
	require.False(t, pooled, "the session is disconnected")
}

// A 401 from the server drops the person's connection, not their grant of
// the App, which other servers receive too, and says how to replace it.
func TestGrantAppRefusedByTheServer(t *testing.T) {
	f := newGrantAppFixture(t, grantAppSetup{})
	f.grant("alice", "ghu-alice")
	alice := sessionContext(aliceSession, "alice")
	refusing := &callToolMockClient{callToolErr: fmt.Errorf("failed to call tool: %w", transport.ErrUnauthorized)}
	f.agg.connPool.Put(aliceSession, "org-bumblebee/beekeeper", refusing)
	require.NoError(t, f.agg.authStore.MarkAuthenticated(context.Background(), aliceSession, "org-bumblebee/beekeeper"))

	_, err := f.agg.callToolWithTokenExchangeRetry(alice, "org-bumblebee/beekeeper", "offer_task", nil, aliceSession, "alice")
	require.ErrorContains(t, err, "server org-bumblebee/beekeeper refused your grant of provider App my-workspaces-app")
	require.ErrorContains(t, err, "core_auth_logout app=my-workspaces-app, then core_auth_login app=my-workspaces-app")
	_, pooled := f.agg.connPool.Get(aliceSession, "org-bumblebee/beekeeper")
	require.False(t, pooled)
	assert.Empty(t, f.handler.cleared, "the grant stays")
}
