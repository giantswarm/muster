package aggregator

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
)

const readyWaitSession = "sess-ready"

// readyWaitFixture is an aggregator with one token-forwarding server per
// name, a capability store and a Server ready wait. Each server's connect in
// a session's fan-out blocks until the test releases it, then stores the
// server's one tool, ping, for the session.
type readyWaitFixture struct {
	a     *AggregatorServer
	store *oauthstore.InMemoryCapabilityStore
	gates map[string]chan struct{}
}

func newReadyWaitFixture(t *testing.T, wait time.Duration, servers ...string) *readyWaitFixture {
	t.Helper()
	a := newBootstrapTestAggregator(t, newConnectGates(), servers...)
	store := oauthstore.NewInMemoryCapabilityStore(time.Hour)
	t.Cleanup(store.Stop)
	a.capabilityStore = store
	a.config.ServerReadyWait = wait
	f := &readyWaitFixture{a: a, store: store, gates: make(map[string]chan struct{}, len(servers))}
	for _, name := range servers {
		f.gates[name] = make(chan struct{})
	}
	a.ssoConnect = func(ctx context.Context, info *ServerInfo, _ string) ssoConnectOutcome {
		select {
		case <-f.gates[info.Name]:
		case <-ctx.Done():
			return ssoConnectFailed
		}
		sessionID := getSessionIDFromContext(ctx)
		if err := store.Set(ctx, sessionID, info.Name, &oauthstore.Capabilities{Tools: []mcp.Tool{{Name: "ping"}}}); err != nil {
			return ssoConnectFailed
		}
		a.markSessionAuthenticatedTo(ctx, sessionID, info.Name)
		return ssoConnected
	}
	return f
}

func (f *readyWaitFixture) release(server string) {
	close(f.gates[server])
}

// start begins the session's fan-out, as its first request does.
func (f *readyWaitFixture) start(t *testing.T) {
	t.Helper()
	require.NotNil(t, f.a.beginSessionBootstrap(ssoSession{userID: "alice", sessionID: readyWaitSession}))
}

// list lists the session's tools and reports how long the listing took.
func (f *readyWaitFixture) list() ([]string, time.Duration) {
	start := time.Now()
	tools := f.a.ListToolsForContext(sessionContext(readyWaitSession, "alice"))
	return namesOf(tools), time.Since(start)
}

// connecting names the servers the session's connect tracker holds.
func (f *readyWaitFixture) connecting() []string {
	return f.a.connects.servers(readyWaitSession)
}

func TestSessionConnects_CountsEachConnectUntilItsEnd(t *testing.T) {
	var connects sessionConnects
	alpha := sessionServer{sessionID: "s1", server: "alpha"}

	endFanOut := connects.begin(alpha)
	endGrant := connects.begin(alpha)
	endOther := connects.begin(sessionServer{sessionID: "s2", server: "beta"})
	assert.True(t, connects.connecting(alpha))
	assert.Equal(t, []string{"alpha"}, connects.servers("s1"), "a server is named once, whatever its connects")
	assert.Equal(t, []string{"beta"}, connects.servers("s2"))

	endFanOut()
	endFanOut()
	assert.True(t, connects.connecting(alpha), "a second end of one connect does not end the other")

	endGrant()
	assert.False(t, connects.connecting(alpha))
	assert.Empty(t, connects.servers("s1"))

	endOther()
	assert.Empty(t, connects.servers("s2"))
}

func TestReadyWait_ZeroIsUnbounded(t *testing.T) {
	a := &AggregatorServer{}
	wait := a.startReadyWait()
	assert.False(t, wait.bounded())
	ctx, cancel := wait.within(t.Context())
	defer cancel()
	_, hasDeadline := ctx.Deadline()
	assert.False(t, hasDeadline)

	a.config.ServerReadyWait = 3 * time.Second
	wait = a.startReadyWait()
	assert.True(t, wait.bounded())
	ctx, cancel = wait.within(t.Context())
	defer cancel()
	deadline, hasDeadline := ctx.Deadline()
	assert.True(t, hasDeadline)
	assert.Equal(t, wait.deadline, deadline)
}

func TestListToolsForContext_ReturnsWithinTheServerReadyWaitWhileAServerConnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReadyWaitFixture(t, 3*time.Second, "alpha", "beta")
		f.start(t)
		f.release("alpha")
		synctest.Wait()

		tools, took := f.list()
		assert.Equal(t, 3*time.Second, took, "the listing waits for beta up to the Server ready wait")
		assert.Contains(t, tools, "x_alpha_ping")
		assert.NotContains(t, tools, "x_beta_ping")
		assert.Equal(t, []string{"beta"}, f.connecting())
		assert.Equal(t, []string{"beta"}, f.a.ListServersConnecting(sessionContext(readyWaitSession, "alice")))

		_, took = f.list()
		assert.Zero(t, took, "a later listing of the same fan-out does not pay the wait again")

		f.release("beta")
		synctest.Wait()
		tools, took = f.list()
		assert.Zero(t, took)
		assert.Contains(t, tools, "x_alpha_ping")
		assert.Contains(t, tools, "x_beta_ping", "listing again after beta connected shows its tools")
		assert.Empty(t, f.connecting())
		assert.Empty(t, f.a.ListServersConnecting(sessionContext(readyWaitSession, "alice")))
	})
}

// After a restart the session's capability store (Valkey on an installation)
// still holds what its servers offered, while the pool holds no connection
// and the fan-out connects them again.
func TestListToolsForContext_ListsStoredServersWithoutWaiting(t *testing.T) {
	stored := func(t *testing.T, f *readyWaitFixture, servers ...string) {
		t.Helper()
		for _, server := range servers {
			require.NoError(t, f.store.Set(t.Context(), readyWaitSession, server,
				&oauthstore.Capabilities{Tools: []mcp.Tool{{Name: "ping"}}}))
		}
	}
	t.Run("every server stored", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newReadyWaitFixture(t, 3*time.Second, "alpha", "beta")
			stored(t, f, "alpha", "beta")
			f.start(t)

			tools, took := f.list()
			assert.Zero(t, took, "every connecting server has a stored entry: nothing to wait for")
			assert.Contains(t, tools, "x_alpha_ping")
			assert.Contains(t, tools, "x_beta_ping")
			assert.Equal(t, []string{"alpha", "beta"}, f.connecting())

			f.release("alpha")
			f.release("beta")
			synctest.Wait()
		})
	})
	t.Run("one server never seen", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newReadyWaitFixture(t, 3*time.Second, "alpha", "beta")
			stored(t, f, "alpha")
			f.start(t)

			tools, took := f.list()
			assert.Equal(t, 3*time.Second, took, "beta was never seen for the session: the listing waits for it")
			assert.Contains(t, tools, "x_alpha_ping", "alpha is listed from the store while it connects")
			assert.NotContains(t, tools, "x_beta_ping")
			assert.Equal(t, []string{"alpha", "beta"}, f.connecting())

			f.release("alpha")
			f.release("beta")
			synctest.Wait()
		})
	})
}

func TestListToolsForContext_ReturnsWithinTheServerReadyWaitWhileAGrantConnectHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newBootstrapTestAggregator(t, newConnectGates())
		store := oauthstore.NewInMemoryCapabilityStore(time.Hour)
		t.Cleanup(store.Stop)
		a.capabilityStore = store
		a.config.ServerReadyWait = 3 * time.Second
		registerSubjectGrantServer(t, a, "https://github.invalid", api.GrantScopeSubject)
		handler := newSubjectGrantMockHandler()
		handler.grant("alice", subjectGrantIssuerURL, subjectGrantToken)
		api.RegisterOAuthHandler(handler)
		t.Cleanup(func() { api.RegisterOAuthHandler(nil) })

		// A connect with the grant that does not answer, in flight for the
		// session.
		hung := make(chan struct{})
		go func() {
			_, _, _ = a.subjectGrantGroup.Do(readyWaitSession+"/github", func() (any, error) {
				<-hung
				return false, nil
			})
		}()
		synctest.Wait()

		ctx := sessionContext(readyWaitSession, "alice")
		start := time.Now()
		a.ListToolsForContext(ctx)
		assert.Equal(t, 3*time.Second, time.Since(start), "the grant adoption is not awaited past the Server ready wait")
		assert.Equal(t, []string{"github"}, a.connects.servers(readyWaitSession), "the adoption's connect is registered while it runs")
		assert.Equal(t, []string{"github"}, a.ListServersConnecting(ctx))
		assert.Empty(t, serverNamesOf(a.ListServersRequiringAuth(ctx)), "a server still connecting awaits no sign-in")

		close(hung)
		synctest.Wait()
		assert.Empty(t, a.connects.servers(readyWaitSession))
		assert.Empty(t, a.ListServersConnecting(ctx))
	})
}

func TestListToolsForContext_ServesAStaleEntryWhileItIsRelisted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := oauthstore.NewInMemoryCapabilityStore(time.Hour)
		t.Cleanup(store.Stop)
		pool := NewSessionConnectionPool(time.Hour)
		t.Cleanup(pool.Stop)
		registry := NewServerRegistry("x")
		a := &AggregatorServer{
			registry:        registry,
			capabilityStore: store,
			connPool:        pool,
			config:          AggregatorConfig{MusterPrefix: "x", ServerReadyWait: 3 * time.Second},
		}
		perSessionServer(t, registry, "pro")
		info, ok := registry.GetServerInfo("pro")
		require.True(t, ok)
		require.NoError(t, store.Set(t.Context(), readyWaitSession, "pro", &oauthstore.Capabilities{
			Tools:    []mcp.Tool{oldListIssues},
			ListedAt: clock.Now().Add(-time.Minute),
		}))
		client := &notifMockClient{tools: []mcp.Tool{newListIssues}, listToolsGate: make(chan struct{})}
		pool.Put(readyWaitSession, "pro", client)
		require.True(t, info.MarkRolled())

		ctx := sessionContext(readyWaitSession, "alice")
		start := time.Now()
		tools := a.ListToolsForContext(ctx)
		assert.Equal(t, 3*time.Second, time.Since(start), "the re-listing is not awaited past the Server ready wait")
		listIssues := listedTool(t, tools, "x_pro_list_issues")
		assert.Contains(t, listIssues.InputSchema.Properties, "Team", "the stale entry is served")

		close(client.listToolsGate)
		synctest.Wait()
		start = time.Now()
		tools = a.ListToolsForContext(ctx)
		assert.Zero(t, time.Since(start))
		listIssues = listedTool(t, tools, "x_pro_list_issues")
		assert.Contains(t, listIssues.InputSchema.Properties, "filters", "the background re-listing stored the new schema")
	})
}

func TestMissingToolsForSession_ReturnsWithinTheServerReadyWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReadyWaitFixture(t, 3*time.Second, "alpha", "beta")
		f.start(t)
		f.release("alpha")
		synctest.Wait()

		start := time.Now()
		missing := f.a.MissingToolsForSession(sessionContext(readyWaitSession, "alice"), []string{"x_alpha_ping", "x_beta_ping"})
		assert.Equal(t, 3*time.Second, time.Since(start))
		assert.Equal(t, []string{"x_beta_ping"}, missing)

		f.release("beta")
		synctest.Wait()
	})
}

func TestCallToolInternal_AnswersRetryForAServerStillConnecting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReadyWaitFixture(t, 3*time.Second, "alpha", "beta")
		f.start(t)
		f.release("alpha")
		synctest.Wait()

		start := time.Now()
		_, err := f.a.CallToolInternal(sessionContext(readyWaitSession, "alice"), "x_beta_ping", nil)
		assert.Equal(t, 3*time.Second, time.Since(start), "the call waits for beta up to the Server ready wait")
		var connecting *api.ServerConnectingError
		require.ErrorAs(t, err, &connecting)
		assert.Equal(t, "beta", connecting.Server)

		owner, isConnecting := f.a.ConnectingOwnerOf(sessionContext(readyWaitSession, "alice"), "x_beta_ping", nil)
		assert.True(t, isConnecting)
		assert.Equal(t, "beta", owner)
		_, isConnecting = f.a.ConnectingOwnerOf(sessionContext(readyWaitSession, "alice"), "x_alpha_ping", nil)
		assert.False(t, isConnecting)

		f.release("beta")
		synctest.Wait()
	})
}

func TestListToolsForContext_UnboundedServerReadyWaitWaitsForTheFanOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReadyWaitFixture(t, 0, "alpha", "beta")
		f.start(t)
		f.release("alpha")
		synctest.Wait()

		listed := make(chan []string)
		go func() {
			tools, _ := f.list()
			listed <- tools
		}()
		synctest.Wait()
		select {
		case <-listed:
			t.Fatal("without a bound the listing waits for every connect of the fan-out")
		default:
		}
		assert.Nil(t, f.a.ListServersConnecting(sessionContext(readyWaitSession, "alice")), "without a bound no listing names a server connecting")
		_, connecting := f.a.ConnectingOwnerOf(sessionContext(readyWaitSession, "alice"), "x_beta_ping", nil)
		assert.False(t, connecting)

		f.release("beta")
		tools := <-listed
		assert.Contains(t, tools, "x_alpha_ping")
		assert.Contains(t, tools, "x_beta_ping")
		synctest.Wait()
	})
}

func listedTool(t *testing.T, tools []mcp.Tool, name string) mcp.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	require.Failf(t, "tool not listed", "%s not in %v", name, namesOf(tools))
	return mcp.Tool{}
}

func serverNamesOf(servers []api.ServerAuthInfo) []string {
	names := make([]string, 0, len(servers))
	for _, s := range servers {
		names = append(names, s.Name)
	}
	return names
}
