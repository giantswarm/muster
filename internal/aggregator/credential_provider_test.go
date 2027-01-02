package aggregator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/credprovider"
)

func credentialProviderConfig() config.CredentialProviderConfig {
	return config.CredentialProviderConfig{
		Enabled:         true,
		GatewayIdentity: "spiffe://cluster.local/ns/agent-platform/sa/substrate-atenet-egress",
		Releasable:      map[string]string{"github": "https://github.com/apps/giantswarm-workspaces"},
	}
}

func TestNewCredentialProvider(t *testing.T) {
	a := &AggregatorServer{}
	p, err := a.newCredentialProvider()
	require.NoError(t, err)
	assert.Nil(t, p, "disabled by default")

	a.config.CredentialProvider = credentialProviderConfig()
	p, err = a.newCredentialProvider()
	require.NoError(t, err)
	require.NotNil(t, p)

	a.config.CredentialProvider.BindingTTL = "fortnight"
	_, err = a.newCredentialProvider()
	assert.ErrorContains(t, err, "bindingTTL")

	a.config.CredentialProvider.BindingTTL = "336h"
	a.config.CredentialProvider.Releasable = nil
	_, err = a.newCredentialProvider()
	assert.Error(t, err)
}

func TestSessionBindingRoutesAreAuthenticatedAndShared(t *testing.T) {
	srv := miniredis.RunT(t)
	client, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{srv.Addr()}, DisableCache: true})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	a := &AggregatorServer{valkeyClient: client, valkeyKeyPrefix: "muster:"}
	a.config.CredentialProvider = credentialProviderConfig()
	mux := http.NewServeMux()
	authenticate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer alice" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(api.WithSubject(r.Context(), "alice")))
		})
	}
	require.NoError(t, a.registerSessionBindingRoutes(mux, authenticate))
	require.NotNil(t, a.credProvider)

	body := `{"actor":"spiffe://substrate-actor.local/actor/kagent/s1","session":"kagent/s1","providers":["github"]}`
	req := httptest.NewRequest(http.MethodPut, credprovider.BindingsPath, strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "the bind needs the person's bearer")

	req = httptest.NewRequest(http.MethodPut, credprovider.BindingsPath, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer alice")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Len(t, srv.Keys(), 1, "the binding is in Valkey, shared by every replica")
}

func TestStartCredentialProviderNeedsTheOAuthServer(t *testing.T) {
	a := &AggregatorServer{}
	require.NoError(t, a.startCredentialProvider(context.Background()), "disabled: nothing to start")

	a.config.CredentialProvider = credentialProviderConfig()
	assert.ErrorContains(t, a.startCredentialProvider(context.Background()), "OAuth server")
	a.stopCredentialProvider(context.Background())
}

// subjectGuardServer is an oauthServer whose ValidateTokenWithSubject refuses
// every request and records it.
type subjectGuardServer struct {
	fakeOAuthServer
	authenticated []string
}

func (s *subjectGuardServer) ValidateTokenWithSubject(http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.authenticated = append(s.authenticated, r.Method+" "+r.URL.Path)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

func TestSubjectRoutesAreAuthenticated(t *testing.T) {
	a := &AggregatorServer{}
	a.config.CredentialProvider = credentialProviderConfig()
	mux := http.NewServeMux()
	guard := &subjectGuardServer{}
	require.NoError(t, a.registerSubjectRoutes(mux, guard))

	for _, route := range []struct{ method, path string }{
		{http.MethodPut, credprovider.BindingsPath},
		{http.MethodDelete, credprovider.BindingsPath + "?actor=spiffe://substrate-actor.local/actor/kagent/s1"},
		{http.MethodDelete, "/user-tokens"},
		{http.MethodDelete, "/auth/mcp-kubernetes"},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			guard.authenticated = nil
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), route.method, route.path, nil))
			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.Len(t, guard.authenticated, 1)
		})
	}
}

// The session bindings API has a listener of its own, so a network policy
// can admit agent-manager alone; with onMainPort off (what the platform
// sets) the aggregator's port no longer serves it.
func TestSessionBindingsOnTheirOwnListener(t *testing.T) {
	off := false
	a := &AggregatorServer{}
	a.config.CredentialProvider = credentialProviderConfig()
	a.config.CredentialProvider.SessionBindings = config.SessionBindingsConfig{ListenAddress: "127.0.0.1:0", OnMainPort: &off}
	mux := http.NewServeMux()
	authenticate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer alice" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(api.WithSubject(r.Context(), "alice")))
		})
	}
	require.NoError(t, a.registerSessionBindingRoutes(mux, authenticate))
	body := `{"actor":"spiffe://substrate-actor.local/actor/kagent/s1","session":"kagent/s1","providers":["github"]}`

	req := httptest.NewRequest(http.MethodPut, credprovider.BindingsPath, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer alice")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code, "not on the aggregator's port")

	require.NoError(t, a.startSessionBindings())
	t.Cleanup(func() { a.stopCredentialProvider(context.Background()) })
	require.NotEmpty(t, a.bindingsAddr)
	for _, tc := range []struct {
		method, path, bearer string
		want                 int
	}{
		{http.MethodPut, credprovider.BindingsPath, "", http.StatusUnauthorized},
		{http.MethodPut, credprovider.BindingsPath, "alice", http.StatusNoContent},
		{http.MethodPatch, credprovider.GrantsPath, "", http.StatusForbidden},
		{http.MethodPost, "/mcp", "alice", http.StatusNotFound},
	} {
		r, err := http.NewRequest(tc.method, "http://"+a.bindingsAddr+tc.path, strings.NewReader(body))
		require.NoError(t, err)
		if tc.bearer != "" {
			r.Header.Set("Authorization", "Bearer "+tc.bearer)
		}
		resp, err := http.DefaultClient.Do(r)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, tc.want, resp.StatusCode, "%s %s", tc.method, tc.path)
	}
}

// With onMainPort unset (the default, deprecated) the API stays on the
// aggregator's port too, so an upgrade keeps working.
func TestSessionBindingsStayOnTheMainPortByDefault(t *testing.T) {
	assert.Equal(t, config.DefaultSessionBindingsAddress, config.SessionBindingsConfig{}.Address())
	assert.Empty(t, config.SessionBindingsConfig{ListenAddress: "-"}.Address())
	assert.True(t, config.SessionBindingsConfig{}.MainPort())
	off := false
	assert.False(t, config.SessionBindingsConfig{OnMainPort: &off}.MainPort())
}

// Local runners fetch on the aggregator's port, behind the person's
// authentication, and only when the configuration names a client and muster
// signs people in with Dex.
func TestLocalRunnerRoute(t *testing.T) {
	dex := config.OAuthServerConfig{Provider: "dex", Dex: config.DexConfig{IssuerURL: "https://dex.example.com"}}
	serve := func(t *testing.T, a *AggregatorServer) *http.ServeMux {
		t.Helper()
		mux := http.NewServeMux()
		authenticate := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r.WithContext(api.WithSubject(r.Context(), "alice")))
			})
		}
		require.NoError(t, a.registerSessionBindingRoutes(mux, authenticate))
		return mux
	}
	post := func(mux *http.ServeMux, bearer string) int {
		req := httptest.NewRequest(http.MethodPost, credprovider.LocalRunnerPath, strings.NewReader(`{"session":"s","provider":"github","use":"git"}`))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	a := &AggregatorServer{}
	a.config.CredentialProvider = credentialProviderConfig()
	a.config.OAuthServer = OAuthServerConfig{Enabled: true, Config: dex}
	assert.Equal(t, http.StatusNotFound, post(serve(t, a), "token"), "off without clients")

	a = &AggregatorServer{}
	a.config.CredentialProvider = credentialProviderConfig()
	a.config.CredentialProvider.LocalRunners.Clients = []string{"beekeeper-runner"}
	a.config.OAuthServer = OAuthServerConfig{Enabled: true, Config: dex}
	mux := serve(t, a)
	assert.Equal(t, http.StatusUnauthorized, post(mux, ""), "needs the person's bearer")
	assert.Equal(t, http.StatusForbidden, post(mux, "muster-access-token"), "and a local runner's sign-in")

	a = &AggregatorServer{}
	a.config.CredentialProvider = credentialProviderConfig()
	a.config.CredentialProvider.LocalRunners.Clients = []string{"beekeeper-runner"}
	a.config.OAuthServer = OAuthServerConfig{Enabled: true, Config: config.OAuthServerConfig{Provider: "google"}}
	assert.ErrorContains(t, a.registerSessionBindingRoutes(http.NewServeMux(), func(h http.Handler) http.Handler { return h }), "issuer", "only with Dex")
}
