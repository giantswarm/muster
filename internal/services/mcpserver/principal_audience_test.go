package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/mcpserver"
	"github.com/giantswarm/muster/v5/internal/services"
)

// listingPrincipals answers AudienceRefusal from audiences, as the
// registry does; the rest of api.OrganizationPrincipalHandler is not used
// here.
type listingPrincipals struct {
	api.OrganizationPrincipalHandler
	audiences []config.PrincipalAudienceConfig
}

func (p *listingPrincipals) AudienceRefusal(audience, serverURL string) error {
	if config.PrincipalAudienceListed(p.audiences, audience, serverURL) {
		return nil
	}
	return api.PrincipalAudienceNotAllowed(audience, serverURL)
}

// listPrincipalAudience registers organization principals whose token for
// audience may be sent to url alone.
func listPrincipalAudience(t *testing.T, audience, url string) {
	t.Helper()
	api.RegisterOrganizationPrincipals(&listingPrincipals{audiences: []config.PrincipalAudienceConfig{{Audience: audience, URLs: []string{url}}}})
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(nil) })
}

// TestStartPrincipalAudienceOffTheList: a server whose principalAudience the
// platform does not list for its URL is Failed with the refusal, as its
// status reason, and is not retried: only muster's configuration or the
// server's spec can change the answer, and both restart it. Nothing reaches
// the server, and the aggregator gets no pending-auth entry from the start.
func TestStartPrincipalAudienceOffTheList(t *testing.T) {
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)
	url := ts.URL + "/mcp"

	tests := map[string]struct {
		audience string
		listed   func()
	}{
		"an unlisted audience":               {audience: "pro", listed: func() { listPrincipalAudience(t, "beekeeper", url) }},
		"a listed audience with another URL": {audience: "beekeeper", listed: func() { listPrincipalAudience(t, "beekeeper", "https://beekeeper.example.com/mcp") }},
		"no organization principals":         {audience: "beekeeper", listed: func() {}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tt.listed()
			var hookRan atomic.Bool
			svc, err := NewService(&api.MCPServer{
				Name: "beekeeper",
				Type: api.MCPServerTypeStreamableHTTP,
				URL:  url,
				Auth: &api.MCPServerAuth{PrincipalAudience: tt.audience},
			}, WithAuthRequiredHook(func(*api.MCPServer, *mcpserver.AuthRequiredError) { hookRan.Store(true) }))
			require.NoError(t, err)
			t.Cleanup(func() { _ = svc.Stop(context.Background()) })

			err = svc.Start(t.Context())

			require.ErrorIs(t, err, api.ErrPrincipalAudienceNotAllowed)
			assert.False(t, api.IsAuthRequiredError(err))
			assert.Equal(t, services.StateFailed, svc.GetState())
			assert.EqualError(t, svc.GetLastError(),
				`principalAudience "`+tt.audience+`" may not be sent to `+url+`: not in aggregator.oauth.server.principalAudiences`)
			assert.Equal(t, api.FailureReasonPrincipalAudienceNotAllowed, svc.GetServiceData()[api.ServiceDataFailureReason])
			assert.Nil(t, svc.GetNextRetryAfter(), "not retried")
			assert.Zero(t, requests.Load(), "nothing reaches the server")
			assert.False(t, hookRan.Load())
		})
	}
}

// listGrantApp lets muster send a person's grant of app to url alone.
func listGrantApp(t *testing.T, app, url string) {
	t.Helper()
	apps := []config.ProviderAppConfig{{Name: app, ServerURLs: []string{url}}}
	api.RegisterGrantAppListing(func(name, serverURL string) bool { return config.ProviderAppServerURLListed(apps, name, serverURL) })
	t.Cleanup(func() { api.RegisterGrantAppListing(nil) })
}

// TestStartGrantAppOffTheList: a server for the organization principal whose
// grantApp the platform does not list for its URL is Failed with the refusal,
// as its status reason, and is not retried, as a principalAudience off the
// list is. Nothing reaches the server. Listed, it awaits its sessions as a
// server without grantApp does.
func TestStartGrantAppOffTheList(t *testing.T) {
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)
	url := ts.URL + "/mcp"

	tests := map[string]struct {
		app    string
		listed func(t *testing.T)
		failed bool
	}{
		"a listed App":                 {app: "my-workspaces-app", listed: func(t *testing.T) { listGrantApp(t, "my-workspaces-app", url) }},
		"an App that does not list it": {app: "my-workspaces-app", listed: func(t *testing.T) { listGrantApp(t, "my-workspaces-app", "https://beekeeper.example.com/mcp") }, failed: true},
		"an App muster does not keep":  {app: "gitlab", listed: func(t *testing.T) { listGrantApp(t, "my-workspaces-app", url) }, failed: true},
		"no listing":                   {app: "my-workspaces-app", listed: func(*testing.T) {}, failed: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			listPrincipalAudience(t, "beekeeper", url)
			tt.listed(t)
			var hookRan atomic.Bool
			svc, err := NewService(&api.MCPServer{
				Name: "beekeeper",
				Type: api.MCPServerTypeStreamableHTTP,
				URL:  url,
				Auth: &api.MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: tt.app},
			}, WithAuthRequiredHook(func(*api.MCPServer, *mcpserver.AuthRequiredError) { hookRan.Store(true) }))
			require.NoError(t, err)
			t.Cleanup(func() { _ = svc.Stop(context.Background()) })

			err = svc.Start(t.Context())

			assert.Zero(t, requests.Load(), "nothing reaches the server")
			if !tt.failed {
				require.True(t, api.IsAuthRequiredError(err), "awaiting its sessions: %v", err)
				assert.Equal(t, services.StateAwaitingSession, svc.GetState())
				assert.True(t, hookRan.Load())
				return
			}
			require.ErrorIs(t, err, api.ErrGrantAppNotAllowed)
			assert.Equal(t, services.StateFailed, svc.GetState())
			assert.EqualError(t, svc.GetLastError(),
				`grantApp "`+tt.app+`" may not be sent to `+url+`: not in aggregator.providerApps[].serverURLs`)
			assert.Equal(t, api.FailureReasonGrantAppNotAllowed, svc.GetServiceData()[api.ServiceDataFailureReason])
			assert.Nil(t, svc.GetNextRetryAfter(), "not retried")
			assert.False(t, hookRan.Load())
		})
	}
}
