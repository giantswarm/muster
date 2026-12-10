package aggregator

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
)

// blockingGetStore holds every single-entry read until released: the read a
// safe-list check makes of a governed server's tools.
type blockingGetStore struct {
	*gatedCapStore
	gets    atomic.Int32
	release chan struct{}
}

func (s *blockingGetStore) Get(ctx context.Context, sessionID, serverName string) (*oauthstore.Capabilities, error) {
	s.gets.Add(1)
	<-s.release
	return s.gatedCapStore.Get(ctx, sessionID, serverName)
}

// A listing does not wait for the safe-list check, and only one check runs
// at a time: the check only logs and publishes a gauge, and its read of a
// governed server's tools may go to the store.
func TestApplyApprovals_DoesNotWaitForTheSafeListCheck(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	api.RegisterGovernance(api.Governance{Readable: true, Servers: []api.GovernedServer{
		{Server: "github", Role: api.GovernanceRoleAgentManager, Safe: []string{"list_repos"}},
	}})
	t.Cleanup(func() { api.RegisterGovernance(api.Governance{}) })
	store := &blockingGetStore{gatedCapStore: r.store, release: make(chan struct{})}
	r.agg.capabilityStore = store
	var started atomic.Int32
	r.agg.safeLists.started = func() { started.Add(1) }

	assert.Equal(t, []string{"x_github_list_repos", "x_tools_ping"}, r.list("s1", "alice"), "answered while the check is held")
	require.Eventually(t, func() bool { return store.gets.Load() == 1 }, 5*time.Second, time.Millisecond)
	r.list("s1", "alice")
	assert.Equal(t, int32(1), started.Load(), "no second check while one runs")

	close(store.release)
	require.Eventually(t, func() bool { return !r.agg.safeLists.running.Load() }, 5*time.Second, time.Millisecond)
}

// panickingGetStore panics on every single-entry read.
type panickingGetStore struct{ *gatedCapStore }

func (s *panickingGetStore) Get(context.Context, string, string) (*oauthstore.Capabilities, error) {
	panic("store bug")
}

// A check that panics is logged and ends; it does not take the process down,
// and the next listing can start one again.
func TestApplyApprovals_ASafeListCheckThatPanicsEnds(t *testing.T) {
	r := newCatalogueRig(t)
	r.signIn(t, "s1", "github", "list_repos")
	api.RegisterGovernance(api.Governance{Readable: true, Servers: []api.GovernedServer{
		{Server: "github", Role: api.GovernanceRoleAgentManager, Safe: []string{"list_repos"}},
	}})
	t.Cleanup(func() { api.RegisterGovernance(api.Governance{}) })
	r.agg.capabilityStore = &panickingGetStore{gatedCapStore: r.store}
	var started atomic.Int32
	r.agg.safeLists.started = func() { started.Add(1) }

	r.list("s1", "alice")
	require.Eventually(t, func() bool { return started.Load() == 1 && !r.agg.safeLists.running.Load() }, 5*time.Second, time.Millisecond)
}
