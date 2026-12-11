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

	"github.com/giantswarm/muster/v5/internal/api"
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
	// The answer is what the servers were when the request was sent, as an
	// API server's would be: a change made while it is held is not in it.
	c.mu.Lock()
	servers, err := append([]musterv1alpha1.MCPServer(nil), c.servers...), c.listErr
	c.mu.Unlock()
	c.lists.Add(1)
	if c.release != nil {
		<-c.release
	}
	if err != nil {
		return nil, err
	}
	return servers, nil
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

// recreate replaces a server with one of the same name and generation and a
// new UID, as deleting and creating it again does.
func (c *countingClient) recreate(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.servers {
		if c.servers[i].Name == name {
			c.servers[i].UID = types.UID("recreated-" + name)
		}
	}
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
	var joined atomic.Int32
	adapter.recent.waiting = func() { joined.Add(1) }
	var wg sync.WaitGroup
	results := make([]int, burst)
	errs := make([]error, burst)
	for i := range burst {
		wg.Go(func() {
			servers, err := adapter.RecentMCPServers(t.Context())
			results[i], errs[i] = len(servers), err
		})
	}
	// Every caller waits on the read before it is let go, so none can
	// find its answer kept: one listing means they shared it.
	require.Eventually(t, func() bool { return joined.Load() == burst }, time.Second, time.Millisecond)
	close(fake.release)
	wg.Wait()

	for i := range burst {
		require.NoError(t, errs[i])
		assert.Equal(t, 2, results[i])
	}
	assert.Equal(t, int32(1), fake.lists.Load())
}

// Within the TTL the listing is reused without a read.
func TestRecentMCPServers_ReusesTheListingWithinItsTTL(t *testing.T) {
	adapter, fake, now := recentTestAdapter(t)

	for range 3 {
		_, err := adapter.RecentMCPServers(t.Context())
		require.NoError(t, err)
	}
	*now = now.Add(recentListingTTL - time.Nanosecond)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int32(1), fake.lists.Load())
}

// Past the TTL a caller gets the listing it has at once, while it is read
// again in the background: the next callers get the new one. A caller does
// not wait for an API-server list (about a second on an installation) only
// because the backstop expired.
func TestRecentMCPServers_PastItsTTLAnswersAtOnceAndReadsAgain(t *testing.T) {
	adapter, fake, now := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	fake.mu.Lock()
	fake.servers = append(fake.servers, recentTestServer("gitea"))
	fake.mu.Unlock()
	fake.release = make(chan struct{})
	refreshed := make(chan struct{})
	adapter.recent.refreshed = func() { close(refreshed) }
	*now = now.Add(recentListingTTL)

	// The read is held: the caller is answered without it.
	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Len(t, servers, 2, "the listing it has")

	close(fake.release)
	<-refreshed
	servers, err = adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Len(t, servers, 3, "the listing read in the background")
	assert.Equal(t, int32(2), fake.lists.Load())
}

// A listing a minute old is not answered: the caller waits for a read. A
// definition change the watch missed shows within a minute.
func TestRecentMCPServers_PastMaxStaleWaitsForARead(t *testing.T) {
	adapter, fake, now := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	fake.mu.Lock()
	fake.servers = append(fake.servers, recentTestServer("gitea"))
	fake.mu.Unlock()
	*now = now.Add(time.Minute)

	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Len(t, servers, 3)
	assert.Equal(t, int32(2), fake.lists.Load())
}

// A change that arrives after the listing was kept: a definition the
// reconciler reads with a new generation (an approval setting changed) drops
// the listing, so the next catalogue reports it at once; a read that finds
// nothing changed (the approval gate reads the server on every call) keeps it.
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

// A change seen while the shared read is held is not in that read's answer
// (the API server answered before it): the listing is kept as older than the
// change, and the next caller reads again.
func TestRecentMCPServers_AChangeDuringTheReadIsNotMissed(t *testing.T) {
	adapter, fake, now := recentTestAdapter(t)
	_, err := adapter.GetMCPServer(t.Context(), "github")
	require.NoError(t, err)
	fake.release = make(chan struct{})

	read := make(chan error, 1)
	go func() {
		_, err := adapter.RecentMCPServers(t.Context())
		read <- err
	}()
	require.Eventually(t, func() bool { return fake.lists.Load() == 1 }, time.Second, time.Millisecond)

	// The reconciler reads the changed server while the listing is held.
	*now = now.Add(time.Second)
	fake.setGeneration("github", 2)
	_, err = adapter.GetMCPServer(t.Context(), "github")
	require.NoError(t, err)
	close(fake.release)
	require.NoError(t, <-read)

	fake.release = nil
	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int32(2), fake.lists.Load(), "the listing older than the change is read again")
	assert.Equal(t, int64(2), generationOf(servers, "github"))
}

// A change only a live listing sees (another reader listed the servers, then
// the reconciler read the server with nothing left to compare) still drops
// the recent listing.
func TestRecentMCPServers_AChangeSeenByALiveListingDropsIt(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	fake.setGeneration("github", 2)
	_, err = adapter.ListMCPServers(t.Context())
	require.NoError(t, err)
	_, err = adapter.GetMCPServer(t.Context(), "github")
	require.NoError(t, err)

	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(2), generationOf(servers, "github"))
}

// A deletion only a live listing sees drops the recent listing too.
func TestRecentMCPServers_ADeletionSeenByALiveListingDropsIt(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	fake.mu.Lock()
	fake.servers = fake.servers[:1]
	fake.mu.Unlock()
	_, err = adapter.ListMCPServers(t.Context())
	require.NoError(t, err)
	_, err = adapter.GetMCPServer(t.Context(), "gitlab")
	require.Error(t, err)

	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Len(t, servers, 1)
}

// A clock that moved back does not make a listing look fresh.
func TestRecentMCPServers_AClockMovedBackReadsAgain(t *testing.T) {
	adapter, fake, now := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	*now = now.Add(-time.Second)
	_, err = adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int32(2), fake.lists.Load())
}

func generationOf(servers []api.MCPServerInfo, name string) int64 {
	for _, server := range servers {
		if server.Name == name {
			return server.Generation
		}
	}
	return 0
}

// A server added and seen only by a live listing drops the recent listing.
func TestRecentMCPServers_AnAdditionSeenByALiveListingDropsIt(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	fake.mu.Lock()
	fake.servers = append(fake.servers, recentTestServer("jira"))
	fake.mu.Unlock()
	_, err = adapter.ListMCPServers(t.Context())
	require.NoError(t, err)
	_, err = adapter.GetMCPServer(t.Context(), "jira")
	require.NoError(t, err)

	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Len(t, servers, 3)
}

// A server deleted and created again under its name, with the same
// generation, is another server: the reconciler's read of it drops the
// recent listing.
func TestRecentMCPServers_ARecreatedServerReadDropsIt(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	fake.recreate("github")
	_, err = adapter.GetMCPServer(t.Context(), "github")
	require.NoError(t, err)

	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "recreated-github", uidOf(servers, "github"))
}

// The same when only a live listing sees the recreated server.
func TestRecentMCPServers_ARecreatedServerListedDropsIt(t *testing.T) {
	adapter, fake, _ := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	fake.recreate("github")
	_, err = adapter.ListMCPServers(t.Context())
	require.NoError(t, err)
	_, err = adapter.GetMCPServer(t.Context(), "github")
	require.NoError(t, err)

	servers, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "recreated-github", uidOf(servers, "github"))
}

func uidOf(servers []api.MCPServerInfo, name string) string {
	for _, server := range servers {
		if server.Name == name {
			return server.UID
		}
	}
	return ""
}

// A failed background read is reported once, by the read itself, however
// many callers were answered the listing they had while it ran.
func TestRecentMCPServers_AFailedBackgroundReadIsReportedOnce(t *testing.T) {
	adapter, fake, now := recentTestAdapter(t)
	_, err := adapter.RecentMCPServers(t.Context())
	require.NoError(t, err)

	fake.mu.Lock()
	fake.listErr = errors.New("the server is currently unable to handle the request")
	fake.mu.Unlock()
	fake.release = make(chan struct{})
	var failures atomic.Int32
	adapter.recent.readFailed = func() { failures.Add(1) }
	*now = now.Add(recentListingTTL)

	for range 5 {
		servers, err := adapter.RecentMCPServers(t.Context())
		require.NoError(t, err)
		assert.Len(t, servers, 2, "the listing it has")
	}

	// A caller after a definition change joins the same read and gets its
	// failure: by then the read has reported it.
	joined := make(chan struct{})
	adapter.recent.waiting = func() { close(joined) }
	adapter.observed.changes.Add(1)
	done := make(chan error, 1)
	go func() {
		_, err := adapter.RecentMCPServers(t.Context())
		done <- err
	}()
	<-joined
	close(fake.release)
	require.Error(t, <-done)
	assert.Equal(t, int32(2), fake.lists.Load(), "one shared read")
	assert.Equal(t, int32(1), failures.Load())
}
