package aggregator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/egress/egresstest"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

const beekeeperTool = "x_org-bumblebee_beekeeper_offer_task"

// tokenPrincipals is an organization principal handler whose TokenFor
// answers "token-<namespace>-<audience>", or err, for the pairs audiences
// lists (as the registry's AudienceRefusal does), and records each request.
type tokenPrincipals struct {
	mu        sync.Mutex
	asked     []string
	err       error
	audiences []config.PrincipalAudienceConfig
}

// listing lists url for audience beekeeper alone.
func listing(url string) []config.PrincipalAudienceConfig {
	return []config.PrincipalAudienceConfig{{Audience: "beekeeper", URLs: []string{url}}}
}

func (p *tokenPrincipals) AudienceRefusal(audience, serverURL string) error {
	if config.PrincipalAudienceListed(p.audiences, audience, serverURL) {
		return nil
	}
	return api.PrincipalAudienceNotAllowed(audience, serverURL)
}

// requests returns the token requests so far.
func (p *tokenPrincipals) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asked...)
}

func (*tokenPrincipals) Authenticate(ctx context.Context, _ string) (context.Context, api.OrganizationPrincipal, error) {
	return ctx, api.OrganizationPrincipal{}, api.ErrNotOrganizationPrincipal
}

func (*tokenPrincipals) PrincipalOf(string) (api.OrganizationPrincipal, bool) {
	return bumblebeePrincipal, true
}

func (*tokenPrincipals) Namespaces() []string {
	return []string{bumblebeePrincipal.Namespace}
}

func (*tokenPrincipals) ActAs(ctx context.Context, _ string) (context.Context, error) {
	return ctx, errors.New("not in this test")
}

func (p *tokenPrincipals) TokenFor(_ context.Context, namespace, audience, serverURL string) (string, error) {
	if err := p.AudienceRefusal(audience, serverURL); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, namespace+"/"+audience)
	if p.err != nil {
		return "", p.err
	}
	return "token-" + namespace + "-" + audience, nil
}

func usePrincipals(t *testing.T, h api.OrganizationPrincipalHandler) {
	t.Helper()
	api.RegisterOrganizationPrincipals(h)
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(nil) })
}

// principalBearer is the Authorization a server for the principal accepts:
// the principal's token for its audience, as tokenPrincipals answers it.
const principalBearer = "Bearer token-org-bumblebee-beekeeper"

// beekeeperBackend is a streamable-http MCP server offering offer_task that,
// as a server for the principal does, answers no request without the
// principal's token (401), the handshake included. It keeps the Authorization
// header of every request it receives, by JSON-RPC method, else by HTTP
// method (the listen stream's GET, a legacy session's DELETE). A legacy
// backend knows no server/discover, so the client's handshake falls back to
// initialize.
type beekeeperBackend struct {
	*httptest.Server
	mu             sync.Mutex
	authorizations map[string][]string
	inOrder        []string
}

func newBeekeeperBackend(t *testing.T, legacy bool) *beekeeperBackend {
	t.Helper()
	return newBeekeeperBackendServing(t, legacy, mcp.NewTool("offer_task"))
}

// newBeekeeperBackendServing is newBeekeeperBackend offering tools instead,
// each answering "offered".
func newBeekeeperBackendServing(t *testing.T, legacy bool, tools ...mcp.Tool) *beekeeperBackend {
	t.Helper()
	return newBeekeeperBackendAccepting(t, legacy, []string{principalBearer}, tools...)
}

// newBeekeeperBackendAccepting is newBeekeeperBackendServing answering the
// requests that carry one of the Authorization values accepted.
func newBeekeeperBackendAccepting(t *testing.T, legacy bool, accepted []string, tools ...mcp.Tool) *beekeeperBackend {
	t.Helper()
	backend := mcpgoserver.NewMCPServer("beekeeper", "0.0.1")
	for _, tool := range tools {
		backend.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("offered"), nil
		})
	}
	return serveBeekeeperBackend(t, backend, legacy, accepted)
}

func serveBeekeeperBackend(t *testing.T, backend *mcpgoserver.MCPServer, legacy bool, accepted []string) *beekeeperBackend {
	t.Helper()
	// Reached as an organization's destination, under a listed private
	// address (egresstest.Serve), not under its loopback Host.
	streamable := mcpgoserver.NewStreamableHTTPServer(backend, mcpgoserver.WithStateful(true), mcpgoserver.WithDisableLocalhostProtection(true))
	b := &beekeeperBackend{authorizations: map[string][]string{}}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &request)
		authorization := r.Header.Get(pkgoauth.HeaderAuthorization)
		method := request.Method
		if method == "" {
			method = r.Method // the listen stream's GET, a session's DELETE
		}
		b.mu.Lock()
		b.authorizations[method] = append(b.authorizations[method], authorization)
		b.inOrder = append(b.inOrder, authorization)
		b.mu.Unlock()
		if !slices.Contains(accepted, authorization) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if legacy && request.Method == string(mcp.MethodServerDiscover) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"Method not found"}}`, request.ID, mcp.METHOD_NOT_FOUND)
			return
		}
		streamable.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		b.CloseClientConnections()
		b.Close()
	})
	egresstest.Serve(t, b.Server)
	return b
}

// receivedInOrder returns the Authorization headers received so far, in the
// order the requests arrived.
func (b *beekeeperBackend) receivedInOrder() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.inOrder...)
}

// received returns the Authorization headers received so far, by method.
func (b *beekeeperBackend) received() map[string][]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string][]string, len(b.authorizations))
	for method, headers := range b.authorizations {
		out[method] = append([]string(nil), headers...)
	}
	return out
}

// requireOnlyThePrincipalsToken checks the backend received the handshake
// (initialize, or server/discover from 2026-07-28) and methods, and every
// request it received carried the principal's token for its audience.
func requireOnlyThePrincipalsToken(t *testing.T, b *beekeeperBackend, methods ...mcp.MCPMethod) {
	t.Helper()
	received := b.received()
	handshakes := len(received[string(mcp.MethodInitialize)]) + len(received[string(mcp.MethodServerDiscover)])
	require.NotZero(t, handshakes, "the backend received no handshake, but %v", received)
	for _, method := range methods {
		require.NotEmpty(t, received[string(method)], "the backend received no %s, but %v", method, received)
	}
	for method, headers := range received {
		for _, authorization := range headers {
			require.Equal(t, principalBearer, authorization, "a %q request", method)
		}
	}
}

// newPrincipalAudienceAggregator registers org-bumblebee/beekeeper, a server
// for the organization principal that names no grantApp, at url.
func newPrincipalAudienceAggregator(t *testing.T, url string) *AggregatorServer {
	t.Helper()
	return newPrincipalAudienceAggregatorFor(t, url, "beekeeper")
}

// newPrincipalAudienceAggregatorFor registers org-bumblebee/beekeeper at url
// with the given principalAudience.
func newPrincipalAudienceAggregatorFor(t *testing.T, url, audience string) *AggregatorServer {
	t.Helper()
	a := newTestAggregatorWithPool(t)
	a.ssoTracker = newSSOTracker()
	a.config.OAuthServer = OAuthServerConfig{
		Enabled: true,
		Config:  config.OAuthServerConfig{Provider: "dex", Dex: config.DexConfig{IssuerURL: "https://dex.example.com"}},
	}
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "org-bumblebee/beekeeper", Namespace: "org-bumblebee"},
		URL:                url,
		AuthConfig:         &api.MCPServerAuth{PrincipalAudience: audience},
	}))
	// The pooled clients hold the backend's listen stream open.
	t.Cleanup(a.connPool.DrainAll)
	return a
}

const beekeeperURL = "https://beekeeper.example.com/mcp"

// noCredentialForAPerson is the refusal of a person's call to
// org-bumblebee/beekeeper while it names no grantApp: it says how the server
// gets a credential for people.
const noCredentialForAPerson = "server org-bumblebee/beekeeper has no credential for a person: muster reaches it with the organization principal's token only. " +
	"To let the people who see it reach it with their own grant, set spec.auth.grantApp to a provider App whose serverURLs list its URL"

func principalOnlyServer() *ServerInfo {
	return &ServerInfo{Name: "org-bumblebee/beekeeper", URL: beekeeperURL, AuthConfig: &api.MCPServerAuth{PrincipalAudience: "beekeeper"}}
}

func TestPrincipalServerAccessRefusal(t *testing.T) {
	usePrincipals(t, &tokenPrincipals{audiences: listing(beekeeperURL)})
	person := sessionContext("person-session", "alice")
	require.EqualError(t, principalServerAccessRefusal(person, principalOnlyServer()), noCredentialForAPerson)
	require.NoError(t, principalServerAccessRefusal(principalContext(), principalOnlyServer()))

	// Off the platform's list, the principal is refused too, with the reason.
	elsewhere := principalOnlyServer()
	elsewhere.URL = "https://attacker.example.com/mcp"
	require.EqualError(t, principalServerAccessRefusal(principalContext(), elsewhere),
		`principalAudience "beekeeper" may not be sent to https://attacker.example.com/mcp: not in aggregator.oauth.server.principalAudiences`)
	require.EqualError(t, principalServerAccessRefusal(person, elsewhere), noCredentialForAPerson)
	require.NoError(t, principalServerAccessRefusal(person, &ServerInfo{Name: "beekeeper", AuthConfig: &api.MCPServerAuth{ForwardToken: true}}))
	require.NoError(t, principalServerAccessRefusal(person, &ServerInfo{Name: "plain"}))
	require.NoError(t, principalServerAccessRefusal(person, nil))

	// The principal is not refused it as a person-only server, and no one
	// signs in to it.
	require.NoError(t, principalServerRefusal(bumblebeePrincipal, principalOnlyServer()))
	require.False(t, needsManualLogin(principalOnlyServer()))
	require.False(t, needsGrant(principalOnlyServer()))
	require.False(t, holdsSubjectGrants(principalOnlyServer()))
}

func TestNewSessionClientOfAPrincipalOnlyServer(t *testing.T) {
	backend := newBeekeeperBackend(t, false)
	principals := &tokenPrincipals{audiences: listing(backend.URL)}
	usePrincipals(t, principals)
	a := newPrincipalAudienceAggregator(t, backend.URL)
	info, _ := a.registry.GetServerInfo("org-bumblebee/beekeeper")

	t.Run("a person is refused before any connection or token", func(t *testing.T) {
		_, err := a.newSessionClient(sessionContext("person-session", "alice"), info, "person-session", "alice", false)
		require.EqualError(t, err, noCredentialForAPerson)
		require.Empty(t, backend.received())
		require.Empty(t, principals.asked)
	})
	t.Run("the principal connects with its token for the server's audience", func(t *testing.T) {
		sc, err := a.newSessionClient(principalContext(), info, bumblebeePrincipal.SessionID(), bumblebeePrincipal.Subject(), false)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sc.client.Close() })
		requireOnlyThePrincipalsToken(t, backend)
	})
	t.Run("a principal muster gets no token for is refused with Dex's reason", func(t *testing.T) {
		principals.err = errors.New("invalid_scope: client bumblebee-principal is not a trusted peer of beekeeper")
		t.Cleanup(func() { principals.err = nil })
		_, err := a.newSessionClient(principalContext(), info, bumblebeePrincipal.SessionID(), bumblebeePrincipal.Subject(), false)
		require.ErrorContains(t, err, "not a trusted peer")
	})
}

// A call made as the principal connects its session to the server on the
// call, with its token on every request from the handshake on, of either
// protocol revision; a person's call to the same tool is refused and reaches
// nothing.
func TestCallToolInternalReachesAPrincipalOnlyServerAsThePrincipal(t *testing.T) {
	for name, legacy := range map[string]bool{"server/discover": false, "initialize": true} {
		t.Run(name, func(t *testing.T) {
			backend := newBeekeeperBackend(t, legacy)
			principals := &tokenPrincipals{audiences: listing(backend.URL)}
			usePrincipals(t, principals)
			useGate(t, &recordingGate{})
			a := newPrincipalAudienceAggregator(t, backend.URL)

			_, err := a.CallToolInternal(sessionContext("person-session", "alice"), beekeeperTool, nil)
			require.EqualError(t, err, noCredentialForAPerson)
			require.Empty(t, backend.received(), "no connection is opened for a person")
			require.Empty(t, principals.asked, "no token is obtained for a person")
			require.Empty(t, a.ListServersRequiringAuth(sessionContext("person-session", "alice")), "no sign-in is offered")

			result, err := a.CallToolInternal(principalContext(), beekeeperTool, nil)
			require.NoError(t, err)
			require.Len(t, result.Content, 1)
			assert.Equal(t, "offered", result.Content[0].(mcp.TextContent).Text)
			methods := []mcp.MCPMethod{mcp.MethodToolsList, mcp.MethodToolsCall}
			if legacy {
				methods = append(methods, mcp.MethodInitialize)
			}
			requireOnlyThePrincipalsToken(t, backend, methods...)
			_, pooled := a.connPool.Get(bumblebeePrincipal.SessionID(), "org-bumblebee/beekeeper")
			require.True(t, pooled, "the connection is the principal session's")

			// The person stays refused once the principal is connected.
			_, err = a.CallToolInternal(sessionContext("person-session", "alice"), beekeeperTool, nil)
			require.EqualError(t, err, noCredentialForAPerson)
		})
	}
}

func TestConnectPrincipalServersBeforeAListing(t *testing.T) {
	backend := newBeekeeperBackend(t, false)
	usePrincipals(t, &tokenPrincipals{audiences: listing(backend.URL)})
	a := newPrincipalAudienceAggregator(t, backend.URL)

	a.connectPrincipalServers(principalContext(), bumblebeePrincipal)
	caps, err := a.capabilityStore.Get(context.Background(), bumblebeePrincipal.SessionID(), "org-bumblebee/beekeeper")
	require.NoError(t, err)
	require.NotNil(t, caps)
	require.Len(t, caps.Tools, 1)
	assert.Equal(t, "offer_task", caps.Tools[0].Name)

	requireOnlyThePrincipalsToken(t, backend, mcp.MethodToolsList)

	// Connected: a later listing opens no second connection.
	lists := len(backend.received()[string(mcp.MethodToolsList)])
	a.connectPrincipalServers(principalContext(), bumblebeePrincipal)
	assert.Len(t, backend.received()[string(mcp.MethodToolsList)], lists)
}

func TestConnectPrincipalServersLeavesAFailingServerToItsBackoff(t *testing.T) {
	backend := newBeekeeperBackend(t, false)
	principals := &tokenPrincipals{err: errors.New("invalid_scope"), audiences: listing(backend.URL)}
	usePrincipals(t, principals)
	a := newPrincipalAudienceAggregator(t, backend.URL)

	a.connectPrincipalServers(principalContext(), bumblebeePrincipal)
	a.connectPrincipalServers(principalContext(), bumblebeePrincipal)
	assert.Len(t, principals.asked, 1, "a failed connect is retried on the tracker's backoff, not on every listing")
	assert.Empty(t, backend.received())
}

// A 401 from the server is no sign-in to send the principal to: its pooled
// connection goes and the call fails with the server's answer.
func TestPrincipalTokenRefusedByTheServer(t *testing.T) {
	usePrincipals(t, &tokenPrincipals{audiences: listing("https://beekeeper.invalid/mcp")})
	a := newPrincipalAudienceAggregator(t, "https://beekeeper.invalid/mcp")
	refusing := &callToolMockClient{callToolErr: fmt.Errorf("failed to call tool: %w", transport.ErrUnauthorized)}
	a.connPool.Put(bumblebeePrincipal.SessionID(), "org-bumblebee/beekeeper", refusing)

	_, err := a.callToolWithTokenExchangeRetry(principalContext(), "org-bumblebee/beekeeper", "offer_task", nil, bumblebeePrincipal.SessionID(), bumblebeePrincipal.Subject())
	require.ErrorContains(t, err, "server org-bumblebee/beekeeper refused the organization principal's token")
	_, pooled := a.connPool.Get(bumblebeePrincipal.SessionID(), "org-bumblebee/beekeeper")
	require.False(t, pooled)
}

func TestPrincipalOnlyServerHidesCapabilitiesCachedForAPerson(t *testing.T) {
	usePrincipals(t, &tokenPrincipals{audiences: listing(beekeeperURL)})
	a := newPrincipalAudienceAggregator(t, beekeeperURL)
	ctx := sessionContext("person-session", "alice")
	const name = "org-bumblebee/beekeeper"
	require.NoError(t, a.capabilityStore.Set(ctx, "person-session", name, &oauthstore.Capabilities{Tools: []mcp.Tool{mcp.NewTool("offer_task")}}))
	require.NotContains(t, a.sessionView(ctx, "person-session", readyWait{}), name)
}

// The status a person reads leaves the server out; the principal's keeps it.
func TestAuthStatusLeavesPrincipalOnlyServersOutForPeople(t *testing.T) {
	usePrincipals(t, &tokenPrincipals{audiences: listing("https://beekeeper.invalid/mcp")})
	a := newPrincipalAudienceAggregator(t, "https://beekeeper.invalid/mcp")
	names := func(ctx context.Context) []string {
		var out []string
		for _, s := range a.sessionAuthStatus(ctx).Servers {
			out = append(out, s.Name)
		}
		return out
	}
	assert.Empty(t, names(sessionContext("person-session", "alice")))
	assert.Equal(t, []string{"org-bumblebee/beekeeper"}, names(principalContext()))
}

// A server whose principalAudience the platform does not list for its URL is
// refused to the principal as well, with the reason, on every path: the call,
// the listing's connect and the session client. Nothing reaches the server and
// no token is asked for: neither an audience off the list (a namespace writer
// naming pro for their own URL) nor a listed audience at another URL.
func TestAPrincipalAudienceOffTheListIsRefusedToThePrincipal(t *testing.T) {
	tests := map[string]struct {
		audience string
		listed   func(backendURL string) []config.PrincipalAudienceConfig
	}{
		"an unlisted audience": {audience: "pro", listed: listing},
		"a listed audience with another URL": {audience: "beekeeper", listed: func(string) []config.PrincipalAudienceConfig {
			return listing(beekeeperURL)
		}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			backend := newBeekeeperBackend(t, false)
			principals := &tokenPrincipals{audiences: tt.listed(backend.URL)}
			usePrincipals(t, principals)
			useGate(t, &recordingGate{})
			a := newPrincipalAudienceAggregatorFor(t, backend.URL, tt.audience)
			want := fmt.Sprintf("principalAudience %q may not be sent to %s: not in aggregator.oauth.server.principalAudiences", tt.audience, backend.URL)

			_, err := a.CallToolInternal(principalContext(), beekeeperTool, nil)
			require.EqualError(t, err, want)
			require.ErrorIs(t, err, api.ErrPrincipalAudienceNotAllowed)

			a.connectPrincipalServers(principalContext(), bumblebeePrincipal)
			info, _ := a.registry.GetServerInfo("org-bumblebee/beekeeper")
			_, err = a.newSessionClient(principalContext(), info, bumblebeePrincipal.SessionID(), bumblebeePrincipal.Subject(), false)
			require.EqualError(t, err, want)
			_, err = newPrincipalClient(principalContext(), info)
			require.EqualError(t, err, want, "refused again right before TokenFor")

			require.Empty(t, principals.requests(), "no token is asked for")
			require.Empty(t, backend.received(), "nothing reaches the server")
			_, pooled := a.connPool.Get(bumblebeePrincipal.SessionID(), "org-bumblebee/beekeeper")
			require.False(t, pooled)

			// A person is refused as before.
			_, err = a.CallToolInternal(sessionContext("person-session", "alice"), beekeeperTool, nil)
			require.EqualError(t, err, noCredentialForAPerson)
		})
	}
}
