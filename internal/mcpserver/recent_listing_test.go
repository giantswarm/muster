package mcpserver

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/muster/v5/internal/client"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// countingClient counts the listings it answers. A listing waits for release
// when it is set, so a test can hold one while others arrive.
type countingClient struct {
	client.MusterClient
	mu      sync.Mutex
	servers []musterv1alpha1.MCPServer
	getErr  error
	listErr error
	lists   atomic.Int32
	release chan struct{}
}

func (c *countingClient) IsKubernetesMode() bool { return true }

func (c *countingClient) ListMCPServers(context.Context, string) ([]musterv1alpha1.MCPServer, error) {
	c.lists.Add(1)
	if c.release != nil {
		<-c.release
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.listErr != nil {
		return nil, c.listErr
	}
	return append([]musterv1alpha1.MCPServer(nil), c.servers...), nil
}

func (c *countingClient) GetMCPServer(_ context.Context, name, _ string) (*musterv1alpha1.MCPServer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.getErr != nil {
		return nil, c.getErr
	}
	for i := range c.servers {
		if c.servers[i].Name == name {
			server := c.servers[i]
			return &server, nil
		}
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "mcpservers"}, name)
}

func (c *countingClient) setGeneration(name string, generation int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.servers {
		if c.servers[i].Name == name {
			c.servers[i].Generation = generation
		}
	}
}

func recentTestServer(name string) musterv1alpha1.MCPServer {
	return musterv1alpha1.MCPServer{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "muster", UID: types.UID("uid-" + name), Generation: 1},
		Spec:       musterv1alpha1.MCPServerSpec{Type: "streamable-http"},
	}
}

// recentTestAdapter is an adapter over two servers whose clock the test moves.
func recentTestAdapter(t *testing.T) (*Adapter, *countingClient, *time.Time) {
	t.Helper()
	fake := &countingClient{servers: []musterv1alpha1.MCPServer{recentTestServer("github"), recentTestServer("gitlab")}}
	adapter := NewAdapterWithClient(fake, "muster")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	adapter.observed.now = func() time.Time { return now }
	return adapter, fake, &now
}

// A burst of catalogue listings on a pod reads the MCPServer objects once:
// every discovery call reports approval settings, and each used to list every
// MCPServer from the API server on its own.
func TestRecentMCPServers_AConcurrentBurstReadsOnce(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)
	fake.release = make(chan struct{})

	const burst = 10
	var wg sync.WaitGroup
	results := make([]int, burst)
	errs := make([]error, burst)
	for i := range burst {
		wg.Go(func() {
			servers, err := adapter.RecentMCPServers(t.Context())
			results[i], errs[i] = len(servers), err
		})
	}
	// Callers that arrive after the shared read ended find its answer kept,
	// so the count holds however the burst interleaves with it.
	require.Eventually(t, func() bool { return fake.lists.Load() == 1 }, time.Second, time.Millisecond)
	close(fake.release)
	wg.Wait()

	for i := range burst {
		require.NoError(t, errs[i])
		assert.Equal(t, 2, results[i])
	}
	assert.Equal(t, int32(1), fake.lists.Load())
}

// Within the TTL the listing is reused; past it, it is read again.
func TestRecentMCPServers_ReusesTheListingWithinItsTTL(t *testing.T) {
	adapter, fake, now := recentTestAdapter(t)

	for range 3 {
		_, err := adapter.RecentMCPServers(t.Context())
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), fake.lists.Load())

	*now = now.Add(recentListingTTL)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int32(2), fake.lists.Load())
}

// A definition the reconciler reads with a new generation (an approval
// setting changed) drops the listing, so the next catalogue reports it at
// once; a read that finds nothing changed (the approval gate reads the
// server on every call) keeps it.
func TestRecentMCPServers_AChangedDefinitionDropsTheListing(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)

	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	_, err = adapter.GetMCPServer(t.Context(), "github")
	require.NoError(t, err)
	_, err = adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int32(1), fake.lists.Load(), "an unchanged definition keeps the listing")

	fake.setGeneration("github", 2)
	_, err = adapter.GetMCPServer(t.Context(), "github")
	require.NoError(t, err)
	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int32(2), fake.lists.Load(), "a changed definition is listed again")
	for _, server := range servers {
		if server.Name == "github" {
			assert.Equal(t, int64(2), server.Generation)
		}
	}
}

// A server found deleted, or one never listed before, drops the listing too.
func TestRecentMCPServers_ADeletedOrNewServerDropsTheListing(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	fake.mu.Lock()
	fake.servers = fake.servers[:1]
	fake.mu.Unlock()
	_, err = adapter.GetMCPServer(t.Context(), "gitlab")
	require.Error(t, err)
	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Len(t, servers, 1)
	assert.Equal(t, int32(2), fake.lists.Load())

	fake.mu.Lock()
	fake.servers = append(fake.servers, recentTestServer("jira"))
	fake.mu.Unlock()
	_, err = adapter.GetMCPServer(t.Context(), "jira")
	require.NoError(t, err)
	servers, err = adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Len(t, servers, 2)
	assert.Equal(t, int32(3), fake.lists.Load())
}

// A failed listing is returned and not kept: the next call reads again.
func TestRecentMCPServers_DoesNotKeepAFailure(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)
	fake.listErr = errors.New("the server is currently unable to handle the request")

	_, err := adapter.RecentMCPServers(t.Context())
	require.Error(t, err)

	fake.mu.Lock()
	fake.listErr = nil
	fake.mu.Unlock()
	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Len(t, servers, 2)
	assert.Equal(t, int32(2), fake.lists.Load())
}

// A caller whose request ends stops waiting; the shared read goes on and
// serves the next caller.
func TestRecentMCPServers_AWaiterLeavesWhenItsRequestEnds(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)
	fake.release = make(chan struct{})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := adapter.RecentMCPServers(ctx)
		done <- err
	}()
	require.Eventually(t, func() bool { return fake.lists.Load() == 1 }, time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("the waiter did not leave when its request ended")
	}

	close(fake.release)
	require.Eventually(t, func() bool {
		servers, err := adapter.RecentMCPServers(t.Context())
		return err == nil && len(servers) == 2
	}, time.Second, time.Millisecond)
	assert.Equal(t, int32(1), fake.lists.Load(), "the abandoned read was kept")
}

// The listing handed out is the caller's own: changing it does not change
// what the next caller gets.
func TestRecentMCPServers_HandsOutACopy(t *testing.T) {
	adapter, _, _ := recentTestAdapter(t)
	first, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	first[0].Name = "changed"

	second, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, "changed", second[0].Name)
}
