package mcpserver

import (
	"context"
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
