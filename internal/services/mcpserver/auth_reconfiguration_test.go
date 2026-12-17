package mcpserver

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

type authInvalidationRecorder struct {
	api.AggregatorHandler
	name string
	auth *api.MCPServerAuth
}

func (r *authInvalidationRecorder) InvalidateServerAuth(name string, auth *api.MCPServerAuth) error {
	r.name, r.auth = name, auth
	return nil
}

func TestUpdateConfigurationInvalidatesAuthBeforeFailedProbe(t *testing.T) {
	backend := startHTTPStatusServer(t, http.StatusServiceUnavailable)
	previous := api.MCPServer{
		Name: "skills",
		Type: api.MCPServerTypeStreamableHTTP,
		URL:  backend.URL,
		Auth: &api.MCPServerAuth{Type: "oauth", ForwardToken: true},
	}
	service, err := NewService(&previous)
	require.NoError(t, err)
	recorder := &authInvalidationRecorder{}
	original := api.GetAggregator()
	api.RegisterAggregator(recorder)
	t.Cleanup(func() { api.RegisterAggregator(original) })

	updated := previous
	updated.Auth = &api.MCPServerAuth{Type: "oauth", GrantScope: api.GrantScopeSubject}
	require.NoError(t, service.UpdateConfiguration(&updated))
	require.Equal(t, "skills", recorder.name)
	require.Equal(t, updated.Auth, recorder.auth)
	require.Error(t, service.Start(t.Context()))
}
