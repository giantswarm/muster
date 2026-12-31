package aggregator

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
)

const (
	replicaSession = "session-1"
	memberOne      = "mc1-mcp-kubernetes"
	memberTwo      = "mc2-mcp-kubernetes"
	soloServer     = "inventory"
)

// gateReplicas are two muster replicas serving one person's session. Each has
// its own registry, routing index and connections; the session's sign-ins,
// its servers' tools and the approvals are in the stores they share. Both
// know the servers from their definitions: two members of the kubernetes
// family and a server without a family, each signed in to per session.
type gateReplicas struct {
	first, second *gateReplica
	capabilities  *oauthstore.InMemoryCapabilityStore
	approvals     *approval.MemoryStore
	manager       *stubMCPServerManager
	workflows     *fakeWorkflows
	ctx           context.Context
}

// gateReplica is one replica. Its connect to a server waits for hold, when
// set, then stores the server's tools for the session as a connect does.
type gateReplica struct {
	*AggregatorServer
	client   *countingMCPClient
	hold     chan struct{}
	connects atomic.Int32
}

// newGateReplicas registers the servers on both replicas: list_pods runs,
// every other tool asks.
func newGateReplicas(t *testing.T) *gateReplicas {
	t.Helper()
	authStore := oauthstore.NewInMemorySessionAuthStore(time.Hour)
	t.Cleanup(authStore.Stop)
	capabilities := oauthstore.NewInMemoryCapabilityStore(time.Hour)
	t.Cleanup(capabilities.Stop)
	approvals := approval.NewMemoryStore()
	api.RegisterApprovalStore(approvals)
	api.RegisterBrowserIdentity(&stubBrowserIdentity{})
	previous := api.GetWorkflow()
	workflows := &fakeWorkflows{defs: map[string]*api.Workflow{}}
	api.RegisterWorkflow(workflows)
	t.Cleanup(func() {
		api.RegisterApprovalStore(nil)
		api.RegisterBrowserIdentity(nil)
		api.RegisterWorkflow(previous)
	})
	readsRun := func() *api.MCPServerApproval {
		return &api.MCPServerApproval{Rule: toolapproval.ApprovalAsk, Tools: map[string]string{"list_pods": toolapproval.ApprovalAllow}}
	}
	return &gateReplicas{
		first:        newGateReplica(t, authStore, capabilities),
		second:       newGateReplica(t, authStore, capabilities),
		capabilities: capabilities,
		approvals:    approvals,
		manager:      registerApprovals(t, map[string]*api.MCPServerApproval{memberOne: readsRun(), memberTwo: readsRun(), soloServer: readsRun()}),
		workflows:    workflows,
		ctx:          personContext(alice, replicaSession),
	}
}

func newGateReplica(t *testing.T, authStore oauthstore.SessionAuthStore, capabilities oauthstore.CapabilityStore) *gateReplica {
	t.Helper()
	tools := []mcp.Tool{{Name: "list_pods"}, {Name: "delete_pod"}}
	r := &gateReplica{
		AggregatorServer: newBootstrapTestAggregator(t, newConnectGates()),
		client:           &countingMCPClient{mockMCPClient: mockMCPClient{tools: tools}},
	}
	r.authStore, r.capabilityStore = authStore, capabilities
	r.config.ServerReadyWait = 3 * time.Second
	r.approval = approvalSettings{page: &approval.Page{PublicURL: "https://muster.example.com"}, ttl: DefaultApprovalTTL}
	r.ssoConnect = func(ctx context.Context, info *ServerInfo, _ string) ssoConnectOutcome {
		r.connects.Add(1)
		if r.hold != nil {
			select {
			case <-r.hold:
			case <-ctx.Done():
				return ssoConnectFailed
			}
		}
		sessionID := getSessionIDFromContext(ctx)
		if err := capabilities.Set(ctx, sessionID, info.Name, &oauthstore.Capabilities{Tools: tools}); err != nil {
			return ssoConnectFailed
		}
		r.connPool.Put(sessionID, info.Name, r.client)
		r.markSessionAuthenticatedTo(ctx, sessionID, info.Name)
		return ssoConnected
	}
	for _, registration := range []ServerRegistration{
		{Name: memberOne, Family: family("kubernetes", "management_cluster")},
		{Name: memberTwo, Family: family("kubernetes", "management_cluster")},
		{Name: soloServer},
	} {
		require.NoError(t, r.registry.RegisterPendingAuth(PendingAuthRegistration{
			ServerRegistration: registration,
			URL:                "https://" + registration.Name + ".example.com",
			AuthInfo:           &AuthInfo{Issuer: "https://dex.example.com"},
			AuthConfig:         &api.MCPServerAuth{ForwardToken: true},
		}))
	}
	return r
}

// startConnecting begins the session's connects through the replica and holds
// them until the returned function is called.
func (r *gateReplica) startConnecting(t *testing.T) (release func()) {
	t.Helper()
	hold := make(chan struct{})
	r.hold = hold
	release = sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	require.NotNil(t, r.beginSessionBootstrap(ssoSession{userID: alice.Subject, sessionID: replicaSession}))
	return release
}

// connect connects the session to servers through the replica.
func (r *gateReplica) connect(t *testing.T, ctx context.Context, servers ...string) {
	t.Helper()
	for _, name := range servers {
		info, ok := r.registry.GetServerInfo(name)
		require.True(t, ok)
		require.Equal(t, ssoConnected, r.ssoConnect(ctx, info, ""))
	}
}

// run calls the workflow on a replica, whose own aggregator dispatches the
// steps.
func (g *gateReplicas) run(on *gateReplica, workflow string) (*mcp.CallToolResult, error) {
	g.workflows.server = on.AggregatorServer
	return on.CallToolInternal(g.ctx, "workflow_"+workflow, map[string]any{"cluster": memberOne})
}

// define adds a workflow with one step per tool, each naming cluster.
func (g *gateReplicas) define(name, cluster string, tools ...string) {
	wf := &api.Workflow{Name: name, Args: map[string]api.ArgDefinition{"cluster": {Type: "string"}}}
	for _, tool := range tools {
		wf.Steps = append(wf.Steps, api.WorkflowStep{ID: tool, Tool: tool, Args: map[string]any{"management_cluster": cluster}})
	}
	g.workflows.defs[name] = wf
}

func (g *gateReplicas) requireRuns(t *testing.T, on *gateReplica, workflow string) {
	t.Helper()
	result, err := g.run(on, workflow)
	require.NoError(t, err)
	require.Empty(t, approvalLink(result), "a workflow whose steps all run must not ask")
	require.False(t, result.IsError)
}

// requireAsks asserts the run asks because of source, and ran nothing.
func (g *gateReplicas) requireAsks(t *testing.T, on *gateReplica, workflow, source string) {
	t.Helper()
	result, err := g.run(on, workflow)
	require.NoError(t, err)
	request, err := g.approvals.Get(context.Background(), approvalIDOf(t, result))
	require.NoError(t, err)
	assert.Equal(t, source, request.Display.Source)
	assert.Empty(t, g.workflows.ran, "asking runs nothing")
}

// A replica learns which server a family tool runs on from a listing, which
// another replica may have answered. The session is connected through the
// first replica, its tools are in the shared store, and the second has listed
// nothing since it started: the same run must get the same answer on both.
func TestWorkflowGate_ReplicaThatListedNothing(t *testing.T) {
	setup := func(t *testing.T) *gateReplicas {
		g := newGateReplicas(t)
		g.first.connect(t, g.ctx, memberOne, memberTwo)
		_ = g.first.ListToolsForContext(g.ctx)
		// Stands for the connection the second replica's first call opens.
		g.second.connPool.Put(replicaSession, memberOne, g.second.client)
		require.True(t, g.first.registry.IsFamilyTool("x_kubernetes_list_pods"))
		require.False(t, g.second.registry.IsFamilyTool("x_kubernetes_list_pods"), "precondition: the second replica listed nothing")
		return g
	}

	t.Run("a workflow that only reads runs on both", func(t *testing.T) {
		g := setup(t)
		g.define("overview", memberOne, "x_kubernetes_list_pods")
		g.requireRuns(t, g.first, "overview")
		g.requireRuns(t, g.second, "overview")
	})
	t.Run("a workflow with a step that asks still asks", func(t *testing.T) {
		g := setup(t)
		g.define("cleanup", memberOne, "x_kubernetes_list_pods", "x_kubernetes_delete_pod")
		g.requireAsks(t, g.second, "cleanup", api.ApprovalSourceConnector)
	})
	t.Run("a workflow with a step no server offers still asks", func(t *testing.T) {
		g := setup(t)
		g.define("unknown", memberOne, "x_kubernetes_list_pods", "x_kubernetes_drain_node")
		g.requireAsks(t, g.second, "unknown", api.ApprovalSourceUnavailable)
	})
	t.Run("a nested workflow's steps are resolved too", func(t *testing.T) {
		g := setup(t)
		g.define("overview", memberOne, "x_kubernetes_list_pods")
		g.define("outer", memberOne, "workflow_overview")
		g.requireRuns(t, g.second, "outer")
	})
	t.Run("a cluster the run chooses takes the strictest member", func(t *testing.T) {
		g := setup(t)
		g.define("chosen", "{{cluster}}", "x_kubernetes_list_pods")
		g.requireRuns(t, g.second, "chosen")

		strict := setup(t)
		strict.define("chosen", "{{cluster}}", "x_kubernetes_list_pods")
		member := strict.manager.servers[memberTwo]
		member.Approval = &api.MCPServerApproval{Rule: toolapproval.ApprovalAsk}
		strict.manager.servers[memberTwo] = member
		strict.requireAsks(t, strict.second, "chosen", api.ApprovalSourceConnector)
	})
	t.Run("a member another session's listing did not cover", func(t *testing.T) {
		g := setup(t)
		other := personContext(bob, "session-2")
		g.second.connect(t, other, memberTwo)
		_ = g.second.ListToolsForContext(other)
		require.Equal(t, []string{memberTwo}, g.second.registry.GetToolServerNames("x_kubernetes_list_pods"))
		g.define("overview", memberOne, "x_kubernetes_list_pods")
		g.requireRuns(t, g.second, "overview")
	})
}

// After a rollout no replica has listed anything, and a person's calls are
// spread over them. A replica that built an approval page has listed the
// tools for it; one that answers with the request another replica made has
// not, so without resolving the steps itself it asks on every call.
func TestWorkflowGate_CallsSpreadOverReplicasAfterARollout(t *testing.T) {
	g := newGateReplicas(t)
	// The replicas that ran before connected the session.
	g.first.connect(t, g.ctx, memberOne, memberTwo)
	g.second.connPool.Put(replicaSession, memberOne, g.second.client)
	g.define("overview", memberOne, "x_kubernetes_list_pods")

	var answers []string
	for _, on := range []*gateReplica{g.first, g.second, g.second, g.first, g.second, g.first, g.first, g.second} {
		result, err := g.run(on, "overview")
		require.NoError(t, err)
		answer := "ran"
		if approvalLink(result) != "" {
			answer = "asked"
		}
		answers = append(answers, answer)
	}
	require.Equal(t, []string{"ran", "ran", "ran", "ran", "ran", "ran", "ran", "ran"}, answers)
}

// The session's first call can reach a replica before the session is
// connected to a step's server: the run waits for the connect in flight, or
// connects, as a call of the step's tool would.
func TestWorkflowGate_ReplicaThatHasNotConnectedTheSession(t *testing.T) {
	for _, tool := range []string{"x_kubernetes_list_pods", "x_inventory_list_pods"} {
		t.Run(tool, func(t *testing.T) {
			t.Run("the connect is in flight", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					g := newGateReplicas(t)
					g.define("overview", memberOne, tool)
					time.AfterFunc(time.Second, g.second.startConnecting(t))
					g.requireRuns(t, g.second, "overview")
				})
			})
			t.Run("the connect outlives the Server ready wait", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					g := newGateReplicas(t)
					g.define("overview", memberOne, tool)
					release := g.second.startConnecting(t)
					start := time.Now()
					result, err := g.run(g.second, "overview")
					var connecting *api.ServerConnectingError
					require.ErrorAs(t, err, &connecting, "the run is retried, not asked about: %v", result)
					assert.Equal(t, 3*time.Second, time.Since(start))
					assert.Empty(t, g.workflows.ran)

					release()
					synctest.Wait()
					g.requireRuns(t, g.second, "overview")
				})
			})
			t.Run("no connect was started", func(t *testing.T) {
				g := newGateReplicas(t)
				g.define("overview", memberOne, tool)
				g.requireRuns(t, g.second, "overview")
				assert.Equal(t, int32(1), g.second.connects.Load(), "only the step's server is connected")
			})
			t.Run("a server the person cannot reach still asks", func(t *testing.T) {
				g := newGateReplicas(t)
				g.define("overview", memberOne, tool)
				g.second.ssoConnect = func(context.Context, *ServerInfo, string) ssoConnectOutcome { return ssoConnectFailed }
				g.requireAsks(t, g.second, "overview", api.ApprovalSourceUnavailable)
			})
		})
	}
}
