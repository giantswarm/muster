package aggregator

import (
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// dataService is an MCPServer service with the service data it publishes.
type dataService struct {
	refusedService
	data map[string]interface{}
}

func (s *dataService) GetServiceData() map[string]interface{} { return s.data }

type dataServiceRegistry struct {
	*stubServiceRegistry
	service *dataService
}

func (r *dataServiceRegistry) Get(name string) (api.ServiceInfo, bool) {
	if name != r.service.name {
		return nil, false
	}
	return r.service, true
}

// TestOwnConnectionRetiresThePendingAuthEntry: a server left with a
// pending-auth entry is registered with its tools once its service holds a
// connection of its own.
func TestOwnConnectionRetiresThePendingAuthEntry(t *testing.T) {
	f := newResetFixture(t, &api.MCPServerAuth{})
	client := &mockMCPClient{tools: []mcp.Tool{{Name: "search"}}}
	f.am.serviceRegistry = &dataServiceRegistry{stubServiceRegistry: newStubServiceRegistry(), service: &dataService{
		refusedService: refusedService{name: "svc", state: api.StateConnected},
		data:           map[string]interface{}{"client": client, "toolPrefix": "svc"},
	}}

	require.False(t, f.am.isServerAuthRequired("svc"), "the event handler must not skip the registration")
	require.NoError(t, f.am.registerSingleServer(t.Context(), "svc"))

	info, exists := f.agg.registry.GetServerInfo("svc")
	require.True(t, exists)
	require.False(t, info.RequiresSessionAuth())
	require.Len(t, info.Tools, 1)
	authenticated, err := f.agg.authStore.IsAuthenticated(t.Context(), "session-a", "svc")
	require.NoError(t, err)
	require.False(t, authenticated, "no session connection outlives the entry")
	authenticated, err = f.agg.authStore.IsAuthenticated(t.Context(), "session-a", "other")
	require.NoError(t, err)
	require.True(t, authenticated, "another server is untouched")
}

// TestSessionSignInKeepsThePendingAuthEntry: a session's sign-in sets the
// service to Connected without a client, which is no connection of muster's.
func TestSessionSignInKeepsThePendingAuthEntry(t *testing.T) {
	f := newResetFixture(t, &api.MCPServerAuth{})
	f.am.serviceRegistry = &dataServiceRegistry{stubServiceRegistry: newStubServiceRegistry(), service: &dataService{
		refusedService: refusedService{name: "svc", state: api.StateConnected},
		data:           map[string]interface{}{"toolPrefix": "svc"},
	}}

	require.True(t, f.am.isServerAuthRequired("svc"))
	require.Error(t, f.am.registerSingleServer(t.Context(), "svc"))
	info, exists := f.agg.registry.GetServerInfo("svc")
	require.True(t, exists)
	require.True(t, info.RequiresSessionAuth())
}

// TestRefusedKeyDropsThePendingAuthEntry: a server that waited for a sign-in
// and now refuses the key added to it asks nobody to sign in.
func TestRefusedKeyDropsThePendingAuthEntry(t *testing.T) {
	f := newResetFixture(t, &api.MCPServerAuth{})
	f.am.serviceRegistry = &dataServiceRegistry{stubServiceRegistry: newStubServiceRegistry(), service: &dataService{
		refusedService: refusedService{name: "svc", state: api.StateFailed, err: errors.New("credential refused")},
		data:           map[string]interface{}{api.ServiceDataFailureReason: api.FailureReasonCredentialRefused},
	}}

	require.False(t, f.am.isServerAuthRequired("svc"), "the event handler must not keep the entry")
	require.NoError(t, f.am.deregisterOnStateChange("svc"))
	_, exists := f.agg.registry.GetServerInfo("svc")
	require.False(t, exists)
}
