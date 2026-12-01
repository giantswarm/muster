package aggregator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
)

// registerAt is the server's 401 reaching the aggregator from serverURL,
// naming issuer, with the authorization server the definition pins (nil for
// none).
func (f *tenantFixture) registerAt(key, uid, serverURL, issuer string, pinned *api.MCPServerAuthAuthorizationServer) error {
	namespace, _ := api.SplitMCPServerKey(key)
	var auth *api.MCPServerAuth
	if pinned != nil {
		auth = &api.MCPServerAuth{AuthorizationServer: pinned}
	}
	return f.am.RegisterServerPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: key, Namespace: namespace, UID: uid},
		URL:                serverURL,
		AuthConfig:         auth,
		AuthInfo:           &AuthInfo{Issuer: issuer},
	})
}

// The people's grants for an organization's connector are dropped when its
// host or its authorization server changes: the tokens were obtained for the
// old destination and must never reach the new one. A registration of the
// same destination (a restart, a retry) keeps them.
func TestTenantSignIns_DroppedWhenTheDestinationChanges(t *testing.T) {
	const (
		github  = "org-a/github"
		miro    = "org-a/miro"
		oldHost = "https://mcp.example.com/mcp"
		newHost = "https://mcp.attacker.example/mcp"
		otherAS = "https://other-idp.example.com"
	)
	for _, backend := range []string{"memory", "valkey"} {
		t.Run(backend+": same destination keeps the grant", func(t *testing.T) {
			f := newTenantFixture(t, backend)
			f.define(github, "uid-g")
			require.NoError(t, f.registerAt(github, "uid-g", oldHost, tenantTestIssuer, nil))
			f.signIn("alice", github, tenantTestIssuer)

			require.NoError(t, f.registerAt(github, "uid-g", oldHost, tenantTestIssuer, nil))
			grant, mark := f.signedIn("alice", github, tenantTestIssuer)
			assert.True(t, grant)
			assert.True(t, mark)
		})

		t.Run(backend+": a new host drops the grant, also one another server shares", func(t *testing.T) {
			f := newTenantFixture(t, backend)
			f.define(github, "uid-g")
			f.define(miro, "uid-m")
			require.NoError(t, f.registerAt(github, "uid-g", oldHost, tenantTestIssuer, nil))
			require.NoError(t, f.registerAt(miro, "uid-m", "https://miro.example.com/mcp", tenantTestIssuer, nil))
			f.signIn("alice", github, tenantTestIssuer)

			require.NoError(t, f.registerAt(github, "uid-g", newHost, tenantTestIssuer, nil))
			grant, mark := f.signedIn("alice", github, tenantTestIssuer)
			assert.False(t, grant, "the grant would reach the new host")
			assert.False(t, mark, "the session signs in again")
		})

		t.Run(backend+": a new authorization server drops the old one's grant", func(t *testing.T) {
			f := newTenantFixture(t, backend)
			f.define(github, "uid-g")
			require.NoError(t, f.registerAt(github, "uid-g", oldHost, tenantTestIssuer, &api.MCPServerAuthAuthorizationServer{Issuer: tenantTestIssuer}))
			f.signIn("alice", github, tenantTestIssuer)

			require.NoError(t, f.registerAt(github, "uid-g", oldHost, otherAS, &api.MCPServerAuthAuthorizationServer{Issuer: otherAS}))
			grant, mark := f.signedIn("alice", github, tenantTestIssuer)
			assert.False(t, grant)
			assert.False(t, mark)
		})

		t.Run(backend+": a new token endpoint of the same issuer drops the grant", func(t *testing.T) {
			f := newTenantFixture(t, backend)
			f.define(github, "uid-g")
			pinned := func(tokenEndpoint string) *api.MCPServerAuthAuthorizationServer {
				return &api.MCPServerAuthAuthorizationServer{
					Issuer:                     tenantTestIssuer,
					AuthorizationEndpoint:      tenantTestIssuer + "/authorize",
					TokenEndpoint:              tokenEndpoint,
					ClientCredentialsSecretRef: &api.ClientCredentialsSecretRef{Name: "github-client"},
				}
			}
			require.NoError(t, f.registerAt(github, "uid-g", oldHost, tenantTestIssuer, pinned(tenantTestIssuer+"/token")))
			f.signIn("alice", github, tenantTestIssuer)

			rotated := pinned(tenantTestIssuer + "/token")
			rotated.ClientCredentialsSecretRef = &api.ClientCredentialsSecretRef{Name: "github-client-v2"}
			require.NoError(t, f.registerAt(github, "uid-g", oldHost, tenantTestIssuer, rotated))
			grant, _ := f.signedIn("alice", github, tenantTestIssuer)
			assert.True(t, grant, "another client Secret sends the tokens nowhere new")

			require.NoError(t, f.registerAt(github, "uid-g", oldHost, tenantTestIssuer, pinned("https://token.attacker.example/token")))
			grant, mark := f.signedIn("alice", github, tenantTestIssuer)
			assert.False(t, grant, "the refresh token would reach the new token endpoint")
			assert.False(t, mark)
		})
	}

	t.Run("valkey: a connector recorded before destinations loses its grants once", func(t *testing.T) {
		f := newTenantFixture(t, "valkey")
		f.define(github, "uid-g")
		// What a muster before destinations left: the owner and the grant,
		// no destination. The host may have changed since.
		issuerKey := api.ServerIssuerKey(github, tenantTestIssuer)
		require.NoError(t, f.owners.AddOwner(context.Background(), "org-a", "uid-g", oauthstore.TenantOwner{Server: github, IssuerKeys: []string{issuerKey}}))
		f.signIn("alice", github, tenantTestIssuer)

		require.NoError(t, f.registerAt(github, "uid-g", newHost, tenantTestIssuer, nil))
		grant, mark := f.signedIn("alice", github, tenantTestIssuer)
		assert.False(t, grant, "an unverified destination drops the grant")
		assert.False(t, mark)

		f.signIn("alice", github, tenantTestIssuer)
		require.NoError(t, f.registerAt(github, "uid-g", newHost, tenantTestIssuer, nil))
		grant, _ = f.signedIn("alice", github, tenantTestIssuer)
		assert.True(t, grant, "once: the destination is recorded now")
	})

	t.Run("valkey: a new host set while muster was down", func(t *testing.T) {
		f := newTenantFixture(t, "valkey")
		f.define(github, "uid-g")
		require.NoError(t, f.registerAt(github, "uid-g", oldHost, tenantTestIssuer, nil))
		f.signIn("alice", github, tenantTestIssuer)

		f.restart()
		require.NoError(t, f.registerAt(github, "uid-g", newHost, tenantTestIssuer, nil))
		grant, mark := f.signedIn("alice", github, tenantTestIssuer)
		assert.False(t, grant)
		assert.False(t, mark)
	})
}
