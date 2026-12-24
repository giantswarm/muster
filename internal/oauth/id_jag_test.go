package oauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/giantswarm/mcp-oauth/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

type idJAGTransport func(*http.Request) (*http.Response, error)

func (transport idJAGTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func idJAGSubject(t *testing.T, subject string) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{"iss": "https://dex.test", "sub": subject, "azp": "muster-dex", "exp": time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(claims) + ".test"
}

func idJAGFixture(t *testing.T) (*TokenExchanger, *ExchangeRequest, *atomic.Int32) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	calls := &atomic.Int32{}
	assertions := map[string]bool{}
	var exchange *ExchangeRequest
	transport := idJAGTransport(func(request *http.Request) (*http.Response, error) {
		var answer any
		switch {
		case strings.Contains(request.URL.Path, ".well-known"):
			issuer := "https://" + request.URL.Host
			answer = map[string]any{"issuer": issuer, "token_endpoint": issuer + "/token", "grant_types_supported": []string{"authorization_code", server.GrantTypeJWTBearer}}
		case request.URL.Host == "dex.test":
			require.NoError(t, request.ParseForm())
			require.Equal(t, "urn:ietf:params:oauth:grant-type:token-exchange", request.Form.Get("grant_type"))
			require.Equal(t, "urn:ietf:params:oauth:token-type:id-jag", request.Form.Get("requested_token_type"))
			require.Equal(t, oidc.TokenTypeIDToken, request.Form.Get("subject_token_type"))
			require.Equal(t, "https://backend.test", request.Form.Get("audience"))
			require.Equal(t, "https://backend.test/mcp", request.Form.Get("resource"))
			require.Equal(t, exchange.Config.ConnectorID, request.Form.Get("connector_id"))
			_, sent := request.Form["connector_id"]
			require.Equal(t, exchange.Config.ConnectorID != "", sent)
			require.Empty(t, request.Form.Get("actor_token"))
			clientID, clientSecret, ok := request.BasicAuth()
			require.True(t, ok)
			require.Equal(t, "muster-dex", clientID)
			require.Equal(t, "dex-secret", clientSecret)
			answer = map[string]any{"access_token": "one-use-id-jag", "issued_token_type": "urn:ietf:params:oauth:token-type:id-jag", "token_type": "N_A", "expires_in": 60}
		case request.URL.Host == "backend.test":
			require.NoError(t, request.ParseForm())
			require.Empty(t, request.Form.Get("scope"))
			require.Equal(t, "urn:ietf:params:oauth:grant-type:jwt-bearer", request.Form.Get("grant_type"))
			require.Equal(t, "one-use-id-jag", request.Form.Get("assertion"))
			require.Equal(t, "urn:ietf:params:oauth:client-assertion-type:jwt-bearer", request.Form.Get("client_assertion_type"))
			require.Empty(t, request.Form.Get("client_secret"))
			require.Empty(t, request.Header.Get("Authorization"))
			assertion := request.Form.Get("client_assertion")
			require.False(t, assertions[assertion])
			assertions[assertion] = true
			parts := strings.Split(assertion, ".")
			require.Len(t, parts, 3)
			var header map[string]any
			decoded, err := base64.RawURLEncoding.DecodeString(parts[0])
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(decoded, &header))
			require.Equal(t, "ES256", header["alg"])
			require.Equal(t, "client-authentication+jwt", header["typ"])
			require.NotEmpty(t, header["kid"])
			decoded, err = base64.RawURLEncoding.DecodeString(parts[1])
			require.NoError(t, err)
			var claims map[string]any
			require.NoError(t, json.Unmarshal(decoded, &claims))
			require.Equal(t, "muster", claims["iss"])
			require.Equal(t, "muster", claims["sub"])
			require.Equal(t, "https://backend.test", claims["aud"])
			require.NotEmpty(t, claims["jti"])
			require.InDelta(t, time.Now().Unix(), claims["iat"], 1)
			require.InDelta(t, time.Now().Add(time.Minute).Unix(), claims["exp"], 1)
			signature, err := base64.RawURLEncoding.DecodeString(parts[2])
			require.NoError(t, err)
			require.Len(t, signature, 64)
			digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
			require.True(t, ecdsa.Verify(&key.PublicKey, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])))
			answer = map[string]any{"access_token": fmt.Sprintf("backend-token-%d", calls.Add(1)), "token_type": "Bearer", "expires_in": 90, "scope": "openid email"}
		default:
			return nil, fmt.Errorf("unexpected endpoint")
		}
		body, err := json.Marshal(answer)
		require.NoError(t, err)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body))), Request: request}, nil
	})
	exchanger := NewTokenExchangerWithOptions(TokenExchangerOptions{AllowPrivateIP: true, HTTPClient: &http.Client{Transport: transport}, ClientAssertionSigner: key})
	exchange = &ExchangeRequest{UserID: "alice", SubjectToken: idJAGSubject(t, "alice"), Config: &api.TokenExchangeConfig{
		Enabled: true, ConnectorID: "local", Scopes: "openid email", ServerName: "platform/backend",
		IdP:   &api.IdPAuthorizationServer{Issuer: "https://dex.test", TokenEndpoint: "https://dex.test/token", ClientID: "muster-dex", ClientSecret: "dex-secret", IsSignInDex: true},
		IDJAG: &api.IDJAGConfig{Issuer: "https://backend.test", Resource: "https://backend.test/mcp", ClientID: "muster"},
	}}
	return exchanger, exchange, calls
}

func TestIDJAGWireContractAndCache(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	first, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "backend-token-1", first.AccessToken)
	require.Equal(t, oidc.TokenTypeAccessToken, first.IssuedTokenType)
	require.WithinDuration(t, time.Now().Add(90*time.Second), first.ExpiresAt, time.Second)
	second, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.True(t, second.FromCache)
	require.Equal(t, first.AccessToken, second.AccessToken)
	request.Config.ServerName = "another/backend"
	third, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.NotEqual(t, first.AccessToken, third.AccessToken)
	request.UserID, request.SubjectToken = "bob", idJAGSubject(t, "bob")
	_, err = exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load())
	request.ForceRefresh = true
	_, err = exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.EqualValues(t, 4, calls.Load())
}

func TestIDJAGAdapterPreservesOpaqueTokenExpiry(t *testing.T) {
	exchanger, request, _ := idJAGFixture(t)
	adapter := NewAdapter(&Manager{tokenExchanger: exchanger, signInDex: &config.DexConfig{IssuerURL: "https://dex.test", ClientID: "muster-dex", ClientSecret: "dex-secret"}})
	configuration := request.Config
	token, err := adapter.ExchangeTokenWithExpiry(t.Context(), request.SubjectToken, request.UserID, configuration)
	require.NoError(t, err)
	require.Equal(t, "backend-token-1", token.AccessToken)
	require.WithinDuration(t, time.Now().Add(90*time.Second), token.ExpiresAt, time.Second)
}

func TestIDJAGCachesNarrowedScope(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	request.Config.Scopes = "openid email profile"
	first, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "openid email", first.Scope)
	second, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.True(t, second.FromCache)
	require.Equal(t, first.Scope, second.Scope)
	require.EqualValues(t, 1, calls.Load())
}

func TestIDJAGReacquiresAfterExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exchanger, request, calls := idJAGFixture(t)
		_, err := exchanger.Exchange(t.Context(), request)
		require.NoError(t, err)
		time.Sleep(91 * time.Second)
		_, err = exchanger.Exchange(t.Context(), request)
		require.NoError(t, err)
		require.EqualValues(t, 2, calls.Load())
	})
}

func TestIDJAGSendsNoConnectorWhenNoneIsConfigured(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	request.Config.ConnectorID = ""
	result, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "backend-token-1", result.AccessToken)
	require.EqualValues(t, 1, calls.Load())
}

func TestIDJAGRejectsUnboundRequests(t *testing.T) {
	for name, change := range map[string]func(*ExchangeRequest){
		"resource absent":      func(request *ExchangeRequest) { request.Config.IDJAG.Resource = "" },
		"server absent":        func(request *ExchangeRequest) { request.Config.ServerName = "" },
		"different subject":    func(request *ExchangeRequest) { request.UserID = "bob" },
		"different Dex client": func(request *ExchangeRequest) { request.Config.IdP.ClientID = "another-client" },
		"delegation": func(request *ExchangeRequest) {
			request.Config.Delegation = &api.TokenExchangeDelegation{ActorToken: "actor"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			exchanger, request, calls := idJAGFixture(t)
			change(request)
			_, err := exchanger.Exchange(t.Context(), request)
			require.Error(t, err)
			require.Zero(t, calls.Load())
		})
	}
}

func TestIDJAGProbeChecksBothAuthorizationServers(t *testing.T) {
	exchanger, request, _ := idJAGFixture(t)
	base := exchanger.idJAGHTTPClient.Transport
	posts := 0
	transport := idJAGTransport(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodPost {
			return base.RoundTrip(request)
		}
		posts++
		require.NoError(t, request.ParseForm())
		if request.URL.Host == "backend.test" {
			require.NotEmpty(t, request.Form.Get("client_assertion"))
		}
		return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Request: request}, nil
	})
	exchanger.idJAGHTTPClient = &http.Client{Transport: transport}
	exchanger.client = oidc.NewTokenExchangeClientWithOptions(oidc.TokenExchangeClientOptions{AllowPrivateIP: true, HTTPClient: exchanger.idJAGHTTPClient})
	err := exchanger.probeIDJAG(t.Context(), request.Config)
	require.Equal(t, api.TokenExchangeFailureNone, api.ClassifyTokenExchangeError(err))
	require.Equal(t, 2, posts)
}

func TestIDJAGProbeConnector(t *testing.T) {
	for name, test := range map[string]struct {
		connectorID string
		want        api.TokenExchangeFailureClass
	}{
		"unset: the person's connector is named per request": {want: api.TokenExchangeFailureNone},
		"configured: Dex does not know it":                   {connectorID: "local", want: api.TokenExchangeFailureConnector},
	} {
		t.Run(name, func(t *testing.T) {
			exchanger, request, _ := idJAGFixture(t)
			request.Config.ConnectorID = test.connectorID
			base := exchanger.idJAGHTTPClient.Transport
			transport := idJAGTransport(func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodPost {
					return base.RoundTrip(request)
				}
				body := `{"error":"invalid_grant"}`
				if request.URL.Host == "dex.test" {
					body = `{"error":"invalid_request","error_description":"Requested connector does not exist."}`
				}
				return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
			})
			exchanger.idJAGHTTPClient = &http.Client{Transport: transport}
			exchanger.client = oidc.NewTokenExchangeClientWithOptions(oidc.TokenExchangeClientOptions{AllowPrivateIP: true, HTTPClient: exchanger.idJAGHTTPClient})
			err := exchanger.probeIDJAG(t.Context(), request.Config)
			require.Equal(t, test.want, api.ClassifyTokenExchangeError(err))
		})
	}
}

func TestIDJAGCacheInvalidation(t *testing.T) {
	for _, removeKey := range []bool{false, true} {
		t.Run(fmt.Sprintf("no-key=%t", removeKey), func(t *testing.T) {
			exchanger, request, calls := idJAGFixture(t)
			_, err := exchanger.Exchange(t.Context(), request)
			require.NoError(t, err)
			if removeKey {
				exchanger.clientAssertionSigner = nil
			}
			exchanger.ClearCache(request)
			require.Zero(t, exchanger.GetCacheStats().CurrentEntries)
			if !removeKey {
				_, err = exchanger.Exchange(t.Context(), request)
				require.NoError(t, err)
				require.EqualValues(t, 2, calls.Load())
			}
		})
	}
}

func TestIDJAGMissingGrantedScope(t *testing.T) {
	exchanger, request, _ := idJAGFixture(t)
	base := exchanger.idJAGHTTPClient.Transport
	exchanger.idJAGHTTPClient.Transport = idJAGTransport(func(request *http.Request) (*http.Response, error) {
		response, err := base.RoundTrip(request)
		if err == nil && request.URL.Host == "backend.test" && request.Method == http.MethodPost {
			require.NoError(t, response.Body.Close())
			response.Body = io.NopCloser(strings.NewReader(`{"access_token":"backend-token","token_type":"Bearer","expires_in":90}`))
		}
		return response, err
	})
	for range 2 {
		result, err := exchanger.Exchange(t.Context(), request)
		require.NoError(t, err)
		require.Empty(t, result.Scope)
	}
}

func TestIDJAGBackendRefusalBypassesCache(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	adapter := NewAdapter(&Manager{tokenExchanger: exchanger, signInDex: &config.DexConfig{IssuerURL: "https://dex.test", ClientID: "muster-dex", ClientSecret: "dex-secret"}})
	first, err := api.ExchangeBackendToken(t.Context(), adapter, request.SubjectToken, request.UserID, request.Config)
	require.NoError(t, err)
	second, err := api.ExchangeBackendToken(api.WithTokenExchangeRefresh(t.Context()), adapter, request.SubjectToken, request.UserID, request.Config)
	require.NoError(t, err)
	require.NotEqual(t, first.AccessToken, second.AccessToken)
	require.EqualValues(t, 2, calls.Load())
}

func TestIDJAGCacheSeparatesOmittedAndExplicitScopes(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	request.Config.Scopes = ""
	_, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	request.Config.Scopes = DefaultOIDCScopes
	result, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.False(t, result.FromCache)
	require.EqualValues(t, 2, calls.Load())
}

func TestIDJAGDiscoveryRefusesPrivateAddressesByDefault(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	fixture, request, _ := idJAGFixture(t)
	exchanger := NewTokenExchangerWithOptions(TokenExchangerOptions{ClientAssertionSigner: fixture.clientAssertionSigner})
	request.Config.IDJAG.Issuer = server.URL
	_, err := exchanger.Exchange(t.Context(), request)
	require.ErrorContains(t, err, "ID-JAG authorization server metadata discovery")
	require.Zero(t, connections.Load(), "metadata discovery must reject private addresses before connecting")
}

func TestIDJAGMissingClientKeyIsCredentialsFailure(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	exchanger.clientAssertionSigner = nil
	_, err := exchanger.Exchange(t.Context(), request)
	require.Equal(t, api.TokenExchangeFailureCredentials, api.ClassifyTokenExchangeError(err))
	require.Zero(t, calls.Load())
	err = exchanger.probeIDJAG(t.Context(), request.Config)
	require.Equal(t, api.TokenExchangeFailureCredentials, api.ClassifyTokenExchangeError(err))
}

func TestIDJAGResourceAuthorizationServerMetadata(t *testing.T) {
	for name, test := range map[string]struct {
		metadata map[string]any
		want     api.TokenExchangeFailureClass
	}{
		"JWT bearer grant listed": {
			metadata: map[string]any{"grant_types_supported": []string{"authorization_code", server.GrantTypeJWTBearer}},
			want:     api.TokenExchangeFailureNone,
		},
		"JWT bearer grant missing": {
			metadata: map[string]any{"grant_types_supported": []string{"authorization_code", "refresh_token"}},
			want:     api.TokenExchangeFailureMetadata,
		},
		"grant_types_supported absent": {
			want: api.TokenExchangeFailureMetadata,
		},
		"ID-JAG profile without the JWT bearer grant": {
			metadata: map[string]any{"authorization_grant_profiles_supported": []string{server.GrantProfileIDJAG}},
			want:     api.TokenExchangeFailureMetadata,
		},
		"issuer identifies another authorization server": {
			metadata: map[string]any{"issuer": "https://other.test", "grant_types_supported": []string{server.GrantTypeJWTBearer}},
			want:     api.TokenExchangeFailureMetadata,
		},
		"issuer differs by a trailing slash": {
			metadata: map[string]any{"issuer": "https://backend.test/", "grant_types_supported": []string{server.GrantTypeJWTBearer}},
			want:     api.TokenExchangeFailureMetadata,
		},
	} {
		t.Run(name, func(t *testing.T) {
			exchanger, request, _ := idJAGFixture(t)
			base := exchanger.idJAGHTTPClient.Transport
			transport := idJAGTransport(func(request *http.Request) (*http.Response, error) {
				if request.Method == http.MethodPost {
					return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Request: request}, nil
				}
				if request.URL.Host != "backend.test" {
					return base.RoundTrip(request)
				}
				document := map[string]any{"issuer": "https://backend.test", "token_endpoint": "https://backend.test/token"}
				maps.Copy(document, test.metadata)
				body, err := json.Marshal(document)
				require.NoError(t, err)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body))), Request: request}, nil
			})
			exchanger.idJAGHTTPClient = &http.Client{Transport: transport}
			exchanger.idJAGMetadataClient = pkgoauth.NewClient(pkgoauth.WithHTTPClient(exchanger.idJAGHTTPClient))
			exchanger.client = oidc.NewTokenExchangeClientWithOptions(oidc.TokenExchangeClientOptions{AllowPrivateIP: true, HTTPClient: exchanger.idJAGHTTPClient})
			err := exchanger.probeIDJAG(t.Context(), request.Config)
			require.Equal(t, test.want, api.ClassifyTokenExchangeError(err), "%v", err)
		})
	}
}
