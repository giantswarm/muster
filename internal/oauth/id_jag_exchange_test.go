package oauth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

func unsignedToken(t *testing.T, overrides map[string]any) string {
	t.Helper()
	claims := map[string]any{"iss": "https://dex.test", "sub": "alice", "aud": "muster-dex", "exp": time.Now().Add(time.Hour).Unix()}
	maps.Copy(claims, overrides)
	body, err := json.Marshal(claims)
	require.NoError(t, err)
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(body) + ".test"
}

// exchangeFirstFixture answers the token exchange before the ID-JAG with
// exchanged and leaves every other request to idJAGFixture.
func exchangeFirstFixture(t *testing.T, exchanged string) (manager *Manager, request *ExchangeRequest, exchanges *[]string, idJAGSubjects *[]string) {
	t.Helper()
	exchanger, request, _ := idJAGFixture(t)
	request.SubjectToken = unsignedToken(t, map[string]any{"iss": "https://hub.test", "aud": []string{"portal", "muster-dex"}, "azp": "portal"})
	request.Config.IdP = nil
	request.Config.DexTokenEndpoint, request.Config.ConnectorID = "https://dex.test/token", "self"
	request.Config.ClientID, request.Config.ClientSecret = "muster-dex", "dex-secret"
	request.Config.ClientCredentialsSecretRef = &api.ClientCredentialsSecretRef{Name: "dex"}
	exchanges, idJAGSubjects = &[]string{}, &[]string{}
	base := exchanger.idJAGHTTPClient.Transport
	transport := idJAGTransport(func(httpRequest *http.Request) (*http.Response, error) {
		if httpRequest.URL.Host != "dex.test" || httpRequest.Method != http.MethodPost {
			return base.RoundTrip(httpRequest)
		}
		require.NoError(t, httpRequest.ParseForm())
		answer := map[string]any{"token_type": "N_A", "expires_in": 60, "access_token": "one-use-id-jag", "issued_token_type": oidc.TokenTypeIDJAG}
		if httpRequest.Form.Get("requested_token_type") == oidc.TokenTypeIDToken {
			require.Equal(t, "self", httpRequest.Form.Get("connector_id"))
			require.Equal(t, DefaultOIDCScopes, httpRequest.Form.Get("scope"))
			*exchanges = append(*exchanges, httpRequest.Form.Get("subject_token"))
			answer = map[string]any{"token_type": "bearer", "expires_in": 3600, "access_token": exchanged, "issued_token_type": oidc.TokenTypeIDToken}
		} else {
			require.Equal(t, oidc.TokenTypeIDJAG, httpRequest.Form.Get("requested_token_type"))
			require.NotContains(t, httpRequest.Form, "connector_id")
			require.Equal(t, "backend.read", httpRequest.Form.Get("scope"))
			*idJAGSubjects = append(*idJAGSubjects, httpRequest.Form.Get("subject_token"))
		}
		clientID, clientSecret, _ := httpRequest.BasicAuth()
		require.Equal(t, "muster-dex:dex-secret", clientID+":"+clientSecret)
		body, err := json.Marshal(answer)
		require.NoError(t, err)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body))), Request: httpRequest}, nil
	})
	request.Config.Scopes = "backend.read"
	rebuilt := NewTokenExchangerWithOptions(TokenExchangerOptions{AllowPrivateIP: true, HTTPClient: &http.Client{Transport: transport}, ClientAssertionSigner: exchanger.clientAssertionSigner})
	manager = &Manager{tokenExchanger: rebuilt, signInDex: &config.DexConfig{IssuerURL: "https://hub.test", ClientID: "muster-hub", ClientSecret: "hub-secret"}}
	return manager, request, exchanges, idJAGSubjects
}

func TestIDJAGAfterExchangeServesTokenOfAnotherClient(t *testing.T) {
	exchanged := unsignedToken(t, map[string]any{"sub": "alice-through-self"})
	manager, request, exchanges, idJAGSubjects := exchangeFirstFixture(t, exchanged)

	first, err := manager.exchangeToken(t.Context(), request.SubjectToken, request.UserID, request.Config)
	require.NoError(t, err)
	require.Equal(t, "backend-token-1", first.AccessToken)
	require.Equal(t, []string{request.SubjectToken}, *exchanges)
	require.Equal(t, []string{exchanged}, *idJAGSubjects)

	second, err := manager.exchangeToken(t.Context(), request.SubjectToken, request.UserID, request.Config)
	require.NoError(t, err)
	require.True(t, second.FromCache)

	other := *request.Config
	other.ServerName = "platform/other"
	_, err = manager.exchangeToken(t.Context(), request.SubjectToken, request.UserID, &other)
	require.NoError(t, err)
	require.Len(t, *exchanges, 1, "servers behind the same Dex share one exchange per caller token")

	_, err = manager.exchangeToken(api.WithTokenExchangeRefresh(t.Context()), request.SubjectToken, request.UserID, request.Config)
	require.NoError(t, err)
	require.Len(t, *exchanges, 2, "a renewal starts from the caller's token")
}

func TestIDJAGAfterExchangeRefusesUnusableSubjects(t *testing.T) {
	for name, claims := range map[string]map[string]any{
		"expired":           {"exp": time.Now().Add(-time.Minute).Unix()},
		"delegated":         {"act": map[string]any{"sub": "agent"}},
		"different subject": {"sub": "bob"},
	} {
		t.Run(name, func(t *testing.T) {
			manager, request, exchanges, _ := exchangeFirstFixture(t, unsignedToken(t, nil))
			_, err := manager.exchangeToken(t.Context(), unsignedToken(t, claims), request.UserID, request.Config)
			require.ErrorIs(t, err, errIdentityAssertion)
			require.Empty(t, *exchanges)
		})
	}
}

func TestIDJAGAfterExchangeRefusesUnusableResult(t *testing.T) {
	for name, exchanged := range map[string]string{
		"another client": unsignedToken(t, map[string]any{"aud": "portal"}),
		"another issuer": unsignedToken(t, map[string]any{"iss": "https://other.test"}),
		"expired":        unsignedToken(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}),
		"opaque":         "opaque",
	} {
		t.Run(name, func(t *testing.T) {
			manager, request, exchanges, idJAGSubjects := exchangeFirstFixture(t, exchanged)
			_, err := manager.exchangeToken(t.Context(), request.SubjectToken, request.UserID, request.Config)
			require.Error(t, err)
			require.Len(t, *exchanges, 1)
			require.Empty(t, *idJAGSubjects)
		})
	}
}

func TestIDJAGAfterExchangeIdP(t *testing.T) {
	manager, request, _, _ := exchangeFirstFixture(t, "")
	request.Config.ExpectedIssuer = "https://issuer.dex.test"
	resolved, err := manager.resolveIdP(t.Context(), request.Config)
	require.NoError(t, err)
	require.Equal(t, &api.IdPAuthorizationServer{Issuer: "https://issuer.dex.test", TokenEndpoint: "https://dex.test/token", ClientID: "muster-dex", ClientSecret: "dex-secret"}, resolved.IdP)

	manager.signInDex.IssuerURL = "https://issuer.dex.test"
	resolved, err = manager.resolveIdP(t.Context(), request.Config)
	require.NoError(t, err)
	require.True(t, resolved.IdP.IsSignInDex)
	manager.signInDex.IssuerURL = "https://hub.test"

	for _, issuer := range []string{"https://issuer.dex.test", "https://hub.test"} {
		configuration := *request.Config
		configuration.IDJAG = &api.IDJAGConfig{Issuer: issuer, Resource: "https://backend.test/mcp"}
		_, err := manager.resolveIdP(t.Context(), &configuration)
		require.ErrorContains(t, err, "never back at Dex", fmt.Sprintf("issuer %s", issuer))
	}

	request.Config.ClientSecret = ""
	_, err = manager.resolveIdP(t.Context(), request.Config)
	require.Equal(t, api.TokenExchangeFailureCredentials, api.ClassifyTokenExchangeError(err))
}

func TestIDJAGAfterExchangeKeepsGuardForAnotherDex(t *testing.T) {
	for name, tt := range map[string]struct {
		signInIssuer string
		guarded      bool
	}{
		"muster's own Dex": {signInIssuer: "https://dex.test"},
		"another Dex":      {signInIssuer: "https://hub.test", guarded: true},
	} {
		t.Run(name, func(t *testing.T) {
			manager, request, exchanges, _ := exchangeFirstFixture(t, unsignedToken(t, nil))
			answers := manager.tokenExchanger.idJAGHTTPClient.Transport
			exchanger := NewTokenExchangerWithOptions(TokenExchangerOptions{ClientAssertionSigner: manager.tokenExchanger.clientAssertionSigner})
			transport, ok := exchanger.idJAGHTTPClient.Transport.(*trustedOriginTransport)
			require.True(t, ok)
			var guardedHosts []string
			transport.platform = answers
			transport.guarded = idJAGTransport(func(outgoing *http.Request) (*http.Response, error) {
				guardedHosts = append(guardedHosts, outgoing.URL.Host)
				return nil, errors.New("private address refused")
			})
			manager.tokenExchanger = exchanger
			manager.signInDex.IssuerURL = tt.signInIssuer

			_, err := manager.exchangeToken(t.Context(), request.SubjectToken, request.UserID, request.Config)
			if !tt.guarded {
				require.NoError(t, err)
				require.Empty(t, guardedHosts)
				return
			}
			require.Error(t, err)
			require.Equal(t, []string{"dex.test"}, guardedHosts)
			require.Empty(t, *exchanges)
		})
	}
}
