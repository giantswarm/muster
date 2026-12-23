package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpserver"
	"github.com/giantswarm/muster/v5/internal/services"
)

const acceptedKey = "Bearer accepted"

func (s *headerSecret) set(value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.value = value
}

// newKeyedService returns a service for an MCP server that answers 401 to
// every request without acceptedKey, and the Secret its key comes from. The
// 401 names OAuth metadata, as a server that also takes sign-ins does.
func newKeyedService(t *testing.T, key string, auth *api.MCPServerAuth) (svc *Service, secret *headerSecret, signIns *int) {
	t.Helper()
	secret = &headerSecret{value: key}
	prev := api.GetSecretCredentialsHandler()
	api.RegisterSecretCredentialsHandler(secret)
	t.Cleanup(func() { api.RegisterSecretCredentialsHandler(prev) })

	streamable := server.NewStreamableHTTPServer(server.NewMCPServer("keyed", "1.0.0"), server.WithStateful(true))
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != acceptedKey {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="http://`+r.Host+`/.well-known/oauth-protected-resource"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		streamable.ServeHTTP(w, r)
	}))
	t.Cleanup(backend.Close)

	signIns = new(int)
	svc, err := NewService(&api.MCPServer{
		Name:      "search",
		Namespace: "org-acme",
		Type:      api.MCPServerTypeStreamableHTTP,
		URL:       backend.URL + "/mcp",
		Auth:      auth,
		HeadersFrom: []api.MCPServerHeaderFrom{{
			Name:      "Authorization",
			ValueFrom: api.MCPServerValueSource{Type: api.ValueSourceTypeSecret, Name: "search-key", Key: "authorization"},
		}},
	}, WithAuthRequiredHook(func(*api.MCPServer, *mcpserver.AuthRequiredError) { *signIns++ }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })
	return svc, secret, signIns
}

// TestRefusedKeyIsAFailureUntilReplaced: a 401 to muster's key asks nobody to sign in, stays Failed on the reconnect schedule,
// and the next attempt connects with the replaced value.
func TestRefusedKeyIsAFailureUntilReplaced(t *testing.T) {
	svc, secret, signIns := newKeyedService(t, "Bearer refused", nil)

	for range UnreachableThreshold + 1 {
		err := svc.Start(t.Context())
		require.Error(t, err)
		require.False(t, api.IsAuthRequiredError(err))
		require.NotContains(t, err.Error(), "Bearer refused")
	}
	require.Equal(t, services.StateFailed, svc.GetState())
	require.Zero(t, *signIns)
	data := svc.GetServiceData()
	require.Equal(t, api.FailureReasonCredentialRefused, data[api.ServiceDataFailureReason])
	require.Equal(t, http.StatusUnauthorized, data[api.ServiceDataLastFailureHTTPStatus])
	require.IsType(t, time.Time{}, data[api.ServiceDataNextRetryAfter])

	secret.set(acceptedKey)
	require.NoError(t, svc.Start(t.Context()))
	require.Equal(t, services.StateConnected, svc.GetState())
	require.NotContains(t, svc.GetServiceData(), api.ServiceDataFailureReason)
	require.Zero(t, *signIns)
}

// TestRevokedKeyIsAFailure: a value refused after the server was
// connected ends the same way as one refused at the first connect.
func TestRevokedKeyIsAFailure(t *testing.T) {
	svc, secret, signIns := newKeyedService(t, acceptedKey, nil)
	require.NoError(t, svc.Start(t.Context()))

	secret.set("Bearer revoked")
	require.Error(t, svc.Restart(t.Context()))
	require.Equal(t, services.StateFailed, svc.GetState())
	require.Zero(t, *signIns)
}

// TestKeyOfAnOAuthServerKeepsTheSignIn: with auth type oauth the
// header serves muster's own connection, and a person can still sign in.
func TestKeyOfAnOAuthServerKeepsTheSignIn(t *testing.T) {
	svc, _, signIns := newKeyedService(t, "Bearer refused", &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth})

	require.True(t, api.IsAuthRequiredError(svc.Start(t.Context())))
	require.Equal(t, services.StateAuthRequired, svc.GetState())
	require.Equal(t, 1, *signIns)
}

// TestRefusedAPIKeyFollowsTheChallenge: an API key outside Authorization
// leaves room for a person's token, so the 401 asks for a sign-in only when
// it names OAuth metadata.
func TestRefusedAPIKeyFollowsTheChallenge(t *testing.T) {
	prev := api.GetSecretCredentialsHandler()
	api.RegisterSecretCredentialsHandler(&headerSecret{value: "refused"})
	t.Cleanup(func() { api.RegisterSecretCredentialsHandler(prev) })

	for name, tc := range map[string]struct {
		challenge string
		want      services.ServiceState
	}{
		"no OAuth metadata": {challenge: `Bearer realm="keys"`, want: services.StateFailed},
		"OAuth metadata": {
			challenge: `Bearer resource_metadata="https://keys.example.com/.well-known/oauth-protected-resource"`,
			want:      services.StateAuthRequired,
		},
	} {
		t.Run(name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", tc.challenge)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(backend.Close)
			svc, err := NewService(&api.MCPServer{
				Name: "keys",
				Type: api.MCPServerTypeStreamableHTTP,
				URL:  backend.URL + "/mcp",
				HeadersFrom: []api.MCPServerHeaderFrom{{
					Name:      "X-API-Key",
					ValueFrom: api.MCPServerValueSource{Type: api.ValueSourceTypeSecret, Name: "keys", Key: "key"},
				}},
			})
			require.NoError(t, err)

			require.Error(t, svc.Start(t.Context()))
			require.Equal(t, tc.want, svc.GetState())
		})
	}
}
