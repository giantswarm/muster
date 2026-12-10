package aggregator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	mcpgoserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/server"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

type idJAGLoginMirror struct{ *mockOAuthHandler }

func (handler *idJAGLoginMirror) StoreLoginIDToken(sessionID, userID, issuer, token string, expiry time.Time) {
	handler.StoreToken(sessionID, userID, issuer, &api.OAuthToken{IDToken: token, ExpiresAt: expiry})
}

type idJAGBackendTokenHandler struct {
	*idJAGLoginMirror
	calls int
}

func (handler *idJAGBackendTokenHandler) ExchangeTokenWithExpiry(context.Context, string, string, *api.TokenExchangeConfig) (*api.OAuthToken, error) {
	handler.calls++
	return &api.OAuthToken{AccessToken: "opaque-backend-token", ExpiresAt: time.Now().Add(90 * time.Second)}, nil
}

func TestIDJAGConnectionsRenewWithoutPoolReplacement(t *testing.T) {
	for _, initialConnection := range []bool{false, true} {
		t.Run(map[bool]string{false: "tool call", true: "initial connection"}[initialConnection], func(t *testing.T) {
			mcpHandler := mcpgoserver.NewStreamableHTTPServer(mcpgoserver.NewMCPServer("backend", "1.0.0", mcpgoserver.WithToolCapabilities(true)))
			var downstream *httptest.Server
			downstream = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if strings.Contains(request.URL.Path, ".well-known") {
					_, _ = fmt.Fprintf(writer, `{"resource":%q,"authorization_servers":["https://issuer.test"]}`, downstream.URL+"/mcp")
					return
				}
				mcpHandler.ServeHTTP(writer, request)
			}))
			t.Cleanup(downstream.Close)
			handler := &idJAGBackendTokenHandler{idJAGLoginMirror: &idJAGLoginMirror{newMockOAuthHandler(true)}}
			api.RegisterOAuthHandler(handler)
			t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
			issuer := "https://muster.test"
			subject := unsignedJWT(t, map[string]any{"sub": "alice", "exp": time.Now().Add(time.Hour).Unix()})
			handler.StoreLoginIDToken("session", "alice", issuer, subject, time.Now().Add(time.Hour))
			aggregator := &AggregatorServer{config: AggregatorConfig{OAuthServer: OAuthServerConfig{Enabled: true, Config: config.OAuthServerConfig{BaseURL: issuer}}}}
			info := &ServerInfo{Name: "backend", URL: downstream.URL + "/mcp", AuthConfig: &api.MCPServerAuth{Type: "oauth", TokenExchange: &api.TokenExchangeConfig{Enabled: true, IDJAG: &api.IDJAGConfig{Issuer: "https://issuer.test", Resource: downstream.URL + "/mcp"}}}}
			ctx := api.WithSessionID(api.WithSubject(t.Context(), "alice"), "session")
			if initialConnection {
				result, err := EstablishConnectionWithTokenExchange(ctx, aggregator, info, issuer)
				require.NoError(t, err)
				t.Cleanup(func() { _ = result.Client.Close() })
				require.True(t, result.TokenExpiry.IsZero())
			} else {
				client, expiry, _, err := aggregator.exchangeTokenAndCreateClient(ctx, info, "session")
				require.NoError(t, err)
				t.Cleanup(func() { _ = client.Close() })
				require.NoError(t, client.Initialize(ctx))
				require.True(t, expiry.IsZero())
			}
			require.Equal(t, 1, handler.calls, "a fresh short-lived token must serve every handshake request without renewal")
		})
	}
}

func TestTokenExchangeRenewsShortLivedTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		headers := makeTokenExchangeHeaderFunc("backend", "initial", time.Now().Add(90*time.Second), func() (string, time.Time, error) {
			calls++
			return "renewed", time.Now().Add(90 * time.Second), nil
		}, nil)
		for range 3 {
			require.Equal(t, "Bearer initial", headers(t.Context())["Authorization"])
		}
		require.Zero(t, calls)
		time.Sleep(46 * time.Second)
		for range 3 {
			require.Equal(t, "Bearer renewed", headers(t.Context())["Authorization"])
		}
		require.Equal(t, 1, calls)
		time.Sleep(46 * time.Second)
		_ = headers(t.Context())
		require.Equal(t, 2, calls)
	})
}

func (handler *idJAGLoginMirror) LoginIDToken(sessionID, issuer string) *api.OAuthToken {
	return handler.GetFullTokenByIssuer(sessionID, issuer)
}

func TestIDJAGRefreshesExpiredContextToken(t *testing.T) {
	for _, failRefresh := range []bool{false, true} {
		t.Run(map[bool]string{false: "renewed", true: "refused"}[failRefresh], func(t *testing.T) {
			handler := &idJAGLoginMirror{newMockOAuthHandler(true)}
			api.RegisterOAuthHandler(handler)
			t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
			expired := unsignedJWT(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()})
			fresh := unsignedJWT(t, map[string]any{"exp": time.Now().Add(time.Hour).Unix()})
			ctx := server.ContextWithIDToken(t.Context(), expired)
			calls := 0
			result := getIDTokenForIDJAG(ctx, "session", "https://muster.test", func(context.Context, string) error {
				calls++
				if failRefresh {
					return errors.New("refused")
				}
				api.StoreLoginIDToken(handler, "session", "person", "https://muster.test", fresh, time.Now().Add(time.Hour))
				return nil
			})
			require.Equal(t, 1, calls)
			if failRefresh {
				require.Empty(t, result)
			} else {
				require.Equal(t, fresh, result)
			}
		})
	}
}

type idJAGRecordingTokenHandler struct {
	*idJAGLoginMirror
	configs []api.TokenExchangeConfig
}

func (handler *idJAGRecordingTokenHandler) ExchangeTokenWithExpiry(_ context.Context, _, _ string, configuration *api.TokenExchangeConfig) (*api.OAuthToken, error) {
	handler.configs = append(handler.configs, *configuration)
	return &api.OAuthToken{AccessToken: "backend-token", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// TestIDJAGExchangeUsesDiscoveredIssuerAndResource: a server with idJAG: {}
// exchanges with the issuer and resource of its RFC 9728 metadata, and the
// audit names the issuer the token came from; the definition keeps its
// unset fields.
func TestIDJAGExchangeUsesDiscoveredIssuerAndResource(t *testing.T) {
	mcpHandler := mcpgoserver.NewStreamableHTTPServer(mcpgoserver.NewMCPServer("backend", "1.0.0", mcpgoserver.WithToolCapabilities(true)))
	var downstream *httptest.Server
	downstream = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.Contains(request.URL.Path, ".well-known") {
			_, _ = fmt.Fprintf(writer, `{"resource":%q,"authorization_servers":[%q]}`, downstream.URL+"/mcp", downstream.URL)
			return
		}
		mcpHandler.ServeHTTP(writer, request)
	}))
	t.Cleanup(downstream.Close)
	trustBackend(t, downstream)

	var logs bytes.Buffer
	logging.InitForCLI(logging.LevelInfo, &logs)
	t.Cleanup(func() { logging.InitForCLI(logging.LevelInfo, io.Discard) })

	handler := &idJAGRecordingTokenHandler{idJAGLoginMirror: &idJAGLoginMirror{newMockOAuthHandler(true)}}
	api.RegisterOAuthHandler(handler)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
	issuer := "https://muster.test"
	subject := unsignedJWT(t, map[string]any{"sub": "alice", "exp": time.Now().Add(time.Hour).Unix()})
	handler.StoreLoginIDToken("session", "alice", issuer, subject, time.Now().Add(time.Hour))
	aggregator := &AggregatorServer{config: AggregatorConfig{OAuthServer: OAuthServerConfig{Enabled: true, Config: config.OAuthServerConfig{BaseURL: issuer}}}}
	info := &ServerInfo{Name: "backend", URL: downstream.URL + "/mcp", AuthConfig: &api.MCPServerAuth{Type: "oauth", TokenExchange: &api.TokenExchangeConfig{Enabled: true, IDJAG: &api.IDJAGConfig{}}}}
	ctx := api.WithSessionID(api.WithSubject(t.Context(), "alice"), "session")

	result, err := EstablishConnectionWithTokenExchange(ctx, aggregator, info, issuer)
	require.NoError(t, err)
	t.Cleanup(func() { _ = result.Client.Close() })

	require.Len(t, handler.configs, 1)
	require.Equal(t, &api.IDJAGConfig{Issuer: downstream.URL, Resource: downstream.URL + "/mcp"}, handler.configs[0].IDJAG)
	require.Equal(t, &api.IDJAGConfig{}, info.AuthConfig.TokenExchange.IDJAG, "the shared definition is never changed")
	require.Contains(t, logs.String(), "action=token_exchange outcome=success")
	require.Contains(t, logs.String(), "details=issuer="+downstream.URL)
}

func TestIDJAGMetadataContradictingPinIsAuditedExchangeFailure(t *testing.T) {
	var downstream *httptest.Server
	downstream = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.Contains(request.URL.Path, ".well-known") {
			_, _ = fmt.Fprintf(writer, `{"resource":%q,"authorization_servers":[%q]}`, downstream.URL+"/mcp", downstream.URL)
			return
		}
		writer.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(downstream.Close)
	trustBackend(t, downstream)

	var logs bytes.Buffer
	logging.InitForCLI(logging.LevelInfo, &logs)
	t.Cleanup(func() { logging.InitForCLI(logging.LevelInfo, io.Discard) })

	handler := &idJAGRecordingTokenHandler{idJAGLoginMirror: &idJAGLoginMirror{newMockOAuthHandler(true)}}
	api.RegisterOAuthHandler(handler)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
	issuer := "https://muster.test"
	subject := unsignedJWT(t, map[string]any{"sub": "alice", "exp": time.Now().Add(time.Hour).Unix()})
	handler.StoreLoginIDToken("session", "alice", issuer, subject, time.Now().Add(time.Hour))
	aggregator := &AggregatorServer{config: AggregatorConfig{OAuthServer: OAuthServerConfig{Enabled: true, Config: config.OAuthServerConfig{BaseURL: issuer}}}}
	info := &ServerInfo{Name: "backend", URL: downstream.URL + "/mcp", AuthConfig: &api.MCPServerAuth{Type: "oauth", TokenExchange: &api.TokenExchangeConfig{Enabled: true, IDJAG: &api.IDJAGConfig{Resource: downstream.URL + "/other"}}}}
	ctx := api.WithSessionID(api.WithSubject(t.Context(), "alice"), "session")

	_, err := EstablishConnectionWithTokenExchange(ctx, aggregator, info, issuer)
	require.Equal(t, api.TokenExchangeFailureMetadata, api.ClassifyTokenExchangeError(err), "%v", err)
	require.Empty(t, handler.configs, "no exchange is made")
	require.Contains(t, logs.String(), "action=token_exchange outcome=failure")
	require.Contains(t, logs.String(), "does not match the backend's RFC 9728 metadata resource")
}
