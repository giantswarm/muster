package aggregator

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
)

// recentManager offers a recent listing (api.MCPServerRecentListing) beside
// the live one and counts the calls of the recent one.
type recentManager struct {
	*stubMCPServerManager
	recent atomic.Int32
}

func (m *recentManager) RecentMCPServers(ctx context.Context) ([]api.MCPServerInfo, error) {
	m.recent.Add(1)
	return m.ListMCPServers(ctx)
}

// The catalogue's approval settings come from the manager's recent listing,
// not from a live listing per discovery call: the catalogue only reports
// them, and a call is decided on a live read of its server.
func TestConnectorApprovals_ReadsTheRecentListing(t *testing.T) {
	stub := &stubMCPServerManager{servers: map[string]api.MCPServerInfo{
		"github": {Name: "github", UID: "uid-github", Approval: &api.MCPServerApproval{Rule: toolapproval.ApprovalAsk}},
	}}
	manager := &recentManager{stubMCPServerManager: stub}
	api.RegisterMCPServerManager(manager)
	t.Cleanup(func() { api.RegisterMCPServerManager(nil) })

	approvals, uids, managed, ok := connectorApprovals(t.Context())

	require.True(t, ok)
	assert.True(t, managed)
	assert.Equal(t, "uid-github", uids["github"])
	require.NotNil(t, approvals["github"])
	assert.Equal(t, toolapproval.ApprovalAsk, approvals["github"].Rule)
	assert.Equal(t, int32(1), manager.recent.Load())
	assert.Equal(t, 1, stub.lists, "only through the recent listing")
}
