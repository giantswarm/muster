package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	oauth "github.com/giantswarm/mcp-oauth"
	oauthhandler "github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

const testDexIssuer = "https://dex.example.com"

var testPrincipal = api.OrganizationPrincipal{
	Organization:    "bumblebee",
	Namespace:       "org-bumblebee",
	ClientID:        "bumblebee-principal",
	Issuer:          testDexIssuer,
	Toolset:         []string{"server:org-bumblebee/beekeeper"},
	MusterNamespace: "muster",
}

// fakePrincipals answers Authenticate with err, or as testPrincipal.
type fakePrincipals struct {
	err error
}

func (f fakePrincipals) Authenticate(ctx context.Context, _ string) (context.Context, api.OrganizationPrincipal, error) {
	if f.err != nil {
		return ctx, testPrincipal, f.err
	}
	ctx = api.WithSubject(ctx, testPrincipal.Subject())
	ctx = api.WithSessionID(ctx, testPrincipal.SessionID())
	return api.WithOrganizationPrincipal(ctx, testPrincipal), testPrincipal, nil
}

func (fakePrincipals) PrincipalOf(string) (api.OrganizationPrincipal, bool) {
	return testPrincipal, true
}

func (fakePrincipals) Namespaces() []string {
	return []string{testPrincipal.Namespace}
}

func (fakePrincipals) ActAs(ctx context.Context, _ string) (context.Context, error) {
	return ctx, errors.New("not in this test")
}

func (fakePrincipals) TokenFor(context.Context, string, string, string) (string, error) {
	return "", errors.New("not in this test")
}

func (fakePrincipals) AudienceRefusal(string, string) error {
	return errors.New("not in this test")
}

func principalServer(t *testing.T) *OAuthHTTPServer {
	t.Helper()
	s := &OAuthHTTPServer{config: config.OAuthServerConfig{
		BaseURL:                "https://muster.example.com",
		Dex:                    config.DexConfig{IssuerURL: testDexIssuer, ClientID: "muster"},
		OrganizationPrincipals: []config.OrganizationPrincipalConfig{{Organization: "bumblebee", Namespace: "org-bumblebee", ClientID: "bumblebee-principal", Toolset: []string{"server:org-bumblebee/beekeeper"}}},
	}}
	s.oauthServer = &oauth.Server{Config: newOAuthServerConfig(s.config, oauthTokenLifetimes{})}
	return s
}

func usePrincipals(t *testing.T, h api.OrganizationPrincipalHandler) {
	t.Helper()
	api.RegisterOrganizationPrincipals(h)
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(nil) })
}

func captureAudit(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logging.InitForCLI(logging.LevelInfo, &buf)
	t.Cleanup(func() { logging.InitForCLI(logging.LevelInfo, os.Stderr) })
	return &buf
}

// servePrincipalFilter sends a request with bearer through
// withOrganizationPrincipals and reports which handler served it, with the
// context the MCP handler got.
func servePrincipalFilter(t *testing.T, s *OAuthHTTPServer, bearer string) (rec *httptest.ResponseRecorder, toMCP, toNext bool, ctx context.Context) {
	t.Helper()
	s.mcpHandler = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { toMCP, ctx = true, r.Context() })
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { toNext = true })
	rec = httptest.NewRecorder()
	s.withOrganizationPrincipals(next).ServeHTTP(rec, requestWithBearer(bearer))
	return rec, toMCP, toNext, ctx
}

func TestWithOrganizationPrincipals_ServesThePrincipalAheadOfMCPOAuth(t *testing.T) {
	buf := captureAudit(t)
	usePrincipals(t, fakePrincipals{})
	s := principalServer(t)
	var authenticated string
	s.onAuthenticated = func(_ context.Context, sessionID string) { authenticated = sessionID }

	rec, toMCP, toNext, ctx := servePrincipalFilter(t, s, "principal-token")
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, toMCP, "the principal is served by the MCP handler")
	require.False(t, toNext, "mcp-oauth never sees the principal's token")
	p, ok := api.OrganizationPrincipalFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, "client:bumblebee-principal", p.Subject())
	// The token bounds the session's lifetime and nothing else: it is no ID
	// token a backend could be given.
	require.Equal(t, "principal-token", GetBearerTokenFromContext(ctx))
	idToken, _ := GetIDTokenFromContext(ctx)
	require.Empty(t, idToken)
	require.Equal(t, testPrincipal.SessionID(), authenticated)
	require.Contains(t, buf.String(), "action=organization_principal_bearer outcome=success subject=client:bumblebee-principal")
	require.Contains(t, buf.String(), "organization=bumblebee namespace=org-bumblebee")
	require.NotContains(t, buf.String(), "principal-token")
}

func TestWithOrganizationPrincipals_Answers(t *testing.T) {
	tests := map[string]struct {
		err       error
		status    int
		challenge string
		toNext    bool
	}{
		"a person's token goes on": {err: api.ErrNotOrganizationPrincipal, status: http.StatusOK, toNext: true},
		"a refusal is forbidden": {
			err:       &api.OrganizationPrincipalRefusal{ClientID: "ci-bot", Reason: `client "ci-bot" is none`},
			status:    http.StatusForbidden,
			challenge: `error="insufficient_scope"`,
		},
		"a token that does not verify is unauthorized": {err: errors.New("token expired"), status: http.StatusUnauthorized, challenge: `error="invalid_token"`},
		"Dex address policy refuses the issuer":        {err: fmt.Errorf("%w: restricted address", api.ErrOrganizationPrincipalConfiguration), status: http.StatusInternalServerError},
		"Dex not answering is unavailable":             {err: fmt.Errorf("%w: keys", api.ErrOrganizationPrincipalUnavailable), status: http.StatusServiceUnavailable},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			buf := captureAudit(t)
			usePrincipals(t, fakePrincipals{err: tt.err})
			rec, toMCP, toNext, _ := servePrincipalFilter(t, principalServer(t), "some-token")
			require.Equal(t, tt.status, rec.Code)
			require.False(t, toMCP)
			require.Equal(t, tt.toNext, toNext)
			if tt.challenge != "" {
				require.Contains(t, rec.Header().Get("WWW-Authenticate"), tt.challenge)
			}
			if tt.status == http.StatusServiceUnavailable {
				require.NotEmpty(t, rec.Header().Get("Retry-After"))
			} else {
				require.Empty(t, rec.Header().Get("Retry-After"))
			}
			if tt.status == http.StatusInternalServerError {
				require.Contains(t, buf.String(), tt.err.Error())
				require.NotContains(t, rec.Body.String(), tt.err.Error())
				require.Empty(t, rec.Header().Get("WWW-Authenticate"))
			}
			if !tt.toNext {
				require.Contains(t, buf.String(), "action=organization_principal_bearer outcome=failure subject=client:")
			}
		})
	}
}

func TestWithOrganizationPrincipals_OffWithoutPrincipals(t *testing.T) {
	s := principalServer(t)
	s.config.OrganizationPrincipals = nil
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	require.Equal(t, fmt.Sprintf("%p", next), fmt.Sprintf("%p", s.withOrganizationPrincipals(next)))

	// Configured but not registered (or no bearer): people's authentication.
	s = principalServer(t)
	_, toMCP, toNext, _ := servePrincipalFilter(t, s, "some-token")
	require.True(t, toNext)
	require.False(t, toMCP)
}

// clientOwnUserInfo is what mcp-oauth puts in context for a Dex client's own
// token it accepted as a forwarded ID token (a trusted audience).
func clientOwnUserInfo() *providers.UserInfo {
	return &providers.UserInfo{
		ID:          pkgoauth.DexClientSubject("ci-bot"),
		Issuer:      testDexIssuer,
		ClientID:    "ci-bot",
		TokenSource: providers.TokenSourceSSO,
	}
}

// A client's own token that mcp-oauth accepted never passes as a person: not
// on the MCP endpoints, not on the endpoints that act as the person, not as
// the broker's subject.
func TestClientOwnTokenNeverPassesAsAPerson(t *testing.T) {
	s := principalServer(t)
	served := false
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served = true })
	ctx := oauthhandler.ContextWithUserInfo(context.Background(), clientOwnUserInfo())

	t.Run("MCP endpoints", func(t *testing.T) {
		buf := captureAudit(t)
		served = false
		rec := httptest.NewRecorder()
		s.createAccessTokenInjectorMiddleware(next).ServeHTTP(rec, requestWithBearer("client-token").WithContext(ctx))
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.False(t, served)
		require.Contains(t, buf.String(), "action=client_own_token outcome=failure subject=client:ci-bot")
	})
	t.Run("endpoints that act as the person", func(t *testing.T) {
		served = false
		rec := httptest.NewRecorder()
		s.withValidatedSubject(next).ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/session-bindings", nil).WithContext(ctx))
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.False(t, served)
	})
	t.Run("the broker's subject", func(t *testing.T) {
		previous := validateBearer
		validateBearer = func(*oauth.Server, context.Context, string) (*providers.UserInfo, error) {
			return clientOwnUserInfo(), nil
		}
		t.Cleanup(func() { validateBearer = previous })
		_, err := s.SessionSubject(context.Background(), "client-token")
		require.ErrorContains(t, err, "names no person")
	})
	t.Run("a person's token of the same Dex is served", func(t *testing.T) {
		person := clientOwnUserInfo()
		person.ID = "CgcxMjM0NTY3EgZnaXRodWI"
		require.False(t, s.isClientOwnToken(person))
		other := clientOwnUserInfo()
		other.Issuer = "https://other.example.com"
		require.False(t, s.isClientOwnToken(other))
	})
}
