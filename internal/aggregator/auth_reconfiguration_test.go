package aggregator

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestInvalidateServerAuthRetiresOldForwardingEntry(t *testing.T) {
	forwarding := &api.MCPServerAuth{Type: "oauth", ForwardToken: true}
	fixture := newResetFixture(t, forwarding)
	require.NoError(t, fixture.am.InvalidateServerAuth("svc", forwarding))
	_, registered := fixture.agg.registry.GetServerInfo("svc")
	require.True(t, registered)

	updated := &api.MCPServerAuth{
		Type:       "oauth",
		GrantScope: api.GrantScopeSubject,
	}
	require.NoError(t, fixture.am.InvalidateServerAuth("svc", updated))
	_, registered = fixture.agg.registry.GetServerInfo("svc")
	require.False(t, registered)
	require.NotNil(t, fixture.agg.reconnects.lookup("svc"))
	require.NoError(t, fixture.am.InvalidateServerAuth("svc", nil))

	authenticated, capabilities, pooled := fixture.state(t, "session-a", "svc")
	require.False(t, authenticated)
	require.True(t, capabilities)
	require.False(t, pooled)

	fixture.reregister(t, updated)
	require.Nil(t, fixture.agg.reconnects.lookup("svc"))
	registeredServer, registered := fixture.agg.registry.GetServerInfo("svc")
	require.True(t, registered)
	require.True(t, registeredServer.AuthConfig.SubjectScoped())
	require.False(t, registeredServer.AuthConfig.ForwardToken)
}

func TestInvalidateServerAuthRetiresOldType(t *testing.T) {
	for _, previous := range []*api.MCPServerAuth{nil, {Type: "oauth"}} {
		fixture := newResetFixture(t, previous)
		require.NoError(t, fixture.am.InvalidateServerAuth("svc", &api.MCPServerAuth{Type: "none"}))
		_, registered := fixture.agg.registry.GetServerInfo("svc")
		require.False(t, registered)
	}
}

func TestScheduledForwardingRetrySkipsSubjectGrantRegistration(t *testing.T) {
	backend := newFlakyBackend(t)
	url := backend.URL + "/mcp"
	server, info, _ := newForwardingTestAggregator(t, url)
	retries := captureSSORetries(server)
	ctx := forwardedTokenIssuedAt(t, time.Now().Add(-30*time.Second))
	backend.fail.Store(http.StatusUnauthorized)
	require.Equal(t, ssoConnectFailed, server.establishSSOConnection(ctx, info, "https://dex.example.com"))
	retry := nextRetry(t, retries)

	manager := &AggregatorManager{aggregatorServer: server}
	updated := &api.MCPServerAuth{Type: "oauth", GrantScope: api.GrantScopeSubject}
	require.NoError(t, manager.InvalidateServerAuth(info.Name, updated))
	require.NoError(t, manager.RegisterServerPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: info.Name},
		URL:                url,
		AuthConfig:         updated,
	}))
	backend.fail.Store(0)
	retry.run()
	_, pooled := server.connPool.Get("session-1", info.Name)
	require.False(t, pooled)
	require.Empty(t, retries)
}
