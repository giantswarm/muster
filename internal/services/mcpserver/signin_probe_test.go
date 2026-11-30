package mcpserver

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpserver"
	"github.com/giantswarm/muster/v5/internal/services"
)

// TestStartSignInServerAcceptingAnonymousProbe: a server that pins an
// authorization server for a person's sign-in, whose backend lists its tools
// without a token and refuses only the calls (Google's remote MCP servers).
// The anonymous probe must not make it Connected with a token-less shared
// client: it settles in Auth Required, exactly as after a 401, so sessions
// are asked to sign in instead of seeing tools whose every call fails.
func TestStartSignInServerAcceptingAnonymousProbe(t *testing.T) {
	ts := startAnonymousMCPServer(t)

	var authRequiredPublished, hookRanBeforePublish atomic.Bool
	var hookErr atomic.Pointer[mcpserver.AuthRequiredError]

	def := &api.MCPServer{
		Name: "google-drive",
		Type: api.MCPServerTypeStreamableHTTP,
		URL:  ts.URL + "/mcp",
		Auth: &api.MCPServerAuth{
			Type: api.MCPServerAuthTypeOAuth,
			AuthorizationServer: &api.MCPServerAuthAuthorizationServer{
				Issuer:                "https://accounts.google.com",
				Scopes:                "https://www.googleapis.com/auth/drive.readonly",
				AuthorizationEndpoint: "https://accounts.google.com/o/oauth2/v2/auth",
				TokenEndpoint:         "https://oauth2.googleapis.com/token",
			},
		},
	}
	svc, err := NewService(def, WithAuthRequiredHook(func(_ *api.MCPServer, authErr *mcpserver.AuthRequiredError) {
		hookErr.Store(authErr)
		hookRanBeforePublish.Store(!authRequiredPublished.Load())
	}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })

	var states []services.ServiceState
	svc.SetStateChangeCallback(func(_ string, _, newState services.ServiceState, _ services.HealthStatus, _ error) {
		states = append(states, newState)
		if newState == services.StateAuthRequired {
			authRequiredPublished.Store(true)
		}
	})

	err = svc.Start(t.Context())

	var authErr *mcpserver.AuthRequiredError
	require.ErrorAs(t, err, &authErr)
	assert.True(t, api.IsAuthRequiredError(err), "the reconciler must classify the result as awaiting a sign-in")
	assert.Equal(t, def.URL, authErr.URL)

	assert.Equal(t, services.StateAuthRequired, svc.GetState())
	assert.NotContains(t, states, services.StateConnected, "the server must never pass through Connected")
	assert.Nil(t, svc.GetMCPClient(), "the token-less probe client must be closed")
	assert.False(t, svc.IsClientReady())
	assert.NotContains(t, svc.GetServiceData(), "client", "no client may be offered for global registration")

	require.NotNil(t, hookErr.Load(), "the aggregator must get a pending-auth entry")
	assert.Same(t, authErr, hookErr.Load())
	assert.True(t, hookRanBeforePublish.Load(), "hook must run before StateAuthRequired is published")
	assert.Equal(t, 0, svc.GetConsecutiveFailures())
}

// TestSignInProbeRefusalBacksOff: a sign-in server whose backend accepts the
// anonymous probe, while no sign-in can work (the pin's client Secret is
// refused, or another MCPServer describes the issuer differently), is retried
// with growing backoff like after a 401: the accepted probe must not reset
// the failure count of the attempts before it. Once the cause is gone, the
// server reads Auth Required with the count cleared.
func TestSignInProbeRefusalBacksOff(t *testing.T) {
	for name, tc := range map[string]struct {
		refuse func(t *testing.T) (clear func())
		want   error
	}{
		"pin Secret refused": {
			refuse: func(t *testing.T) func() {
				secrets := &stubSecretHandler{}
				secrets.fail(errProtected)
				prev := api.GetSecretCredentialsHandler()
				api.RegisterSecretCredentialsHandler(secrets)
				t.Cleanup(func() { api.RegisterSecretCredentialsHandler(prev) })
				return func() { secrets.fail(nil) }
			},
			want: api.ErrSecretProtected,
		},
		"authorization server conflict": {
			refuse: func(t *testing.T) func() {
				aggregator := &conflictAggregator{
					conflict: fmt.Errorf("server google-drive: %w", api.ErrAuthorizationServerConflict),
				}
				prev := api.GetAggregator()
				api.RegisterAggregator(aggregator)
				t.Cleanup(func() { api.RegisterAggregator(prev) })
				return func() { aggregator.conflict = nil }
			},
			want: api.ErrAuthorizationServerConflict,
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearRefusal := tc.refuse(t)
			ts := startAnonymousMCPServer(t)

			svc, err := NewService(&api.MCPServer{
				Name:      "google-drive",
				Namespace: "agent-platform",
				UID:       "uid-google-drive",
				Type:      api.MCPServerTypeStreamableHTTP,
				URL:       ts.URL + "/mcp",
				Auth: &api.MCPServerAuth{
					Type: api.MCPServerAuthTypeOAuth,
					AuthorizationServer: &api.MCPServerAuthAuthorizationServer{
						Issuer:                     "https://accounts.google.com",
						AuthorizationEndpoint:      "https://accounts.google.com/o/oauth2/v2/auth",
						TokenEndpoint:              "https://oauth2.googleapis.com/token",
						ClientCredentialsSecretRef: &api.ClientCredentialsSecretRef{Name: "google-drive-client"},
					},
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = svc.Stop(context.Background()) })

			for attempt := 1; attempt <= 3; attempt++ {
				err := svc.Start(t.Context())
				require.ErrorIs(t, err, tc.want)
				assert.False(t, api.IsAuthRequiredError(err))
				assert.Equal(t, services.StateFailed, svc.GetState())
				assert.Equal(t, attempt, svc.GetConsecutiveFailures(), "attempt %d: the accepted probe must not reset the backoff", attempt)
				assert.Nil(t, svc.GetMCPClient(), "the token-less probe client is closed on a refusal too")
			}

			clearRefusal()
			require.True(t, api.IsAuthRequiredError(svc.Start(t.Context())))
			assert.Equal(t, services.StateAuthRequired, svc.GetState())
			assert.Equal(t, 0, svc.GetConsecutiveFailures(), "a usable sign-in clears the backoff")
		})
	}
}
