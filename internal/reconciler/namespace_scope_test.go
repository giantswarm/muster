package reconciler

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

const testMusterNamespace = "agent-platform"

// TestDetectorScopesTheWatchPerResourceType: MCPServer objects are watched in
// all namespaces only with a namespace selector; Workflow objects in muster's
// namespace and, when told so, the organizations'.
func TestDetectorScopesTheWatchPerResourceType(t *testing.T) {
	d, err := NewKubernetesDetector(nil, testMusterNamespace)
	require.NoError(t, err)

	opts := d.cacheOptions()
	assert.Equal(t, []string{testMusterNamespace}, namespaceKeys(opts.DefaultNamespaces))
	assert.Nil(t, opts.ByObject, "off by default: MCPServer objects stay in muster's namespace")

	d.WatchMCPServerScope(config.NamespaceSelectors{labels.SelectorFromSet(labels.Set{"team": "a"})}, nil)
	opts = d.cacheOptions()
	assert.Equal(t, []string{testMusterNamespace}, namespaceKeys(opts.DefaultNamespaces), "Workflow objects stay in muster's namespace")
	require.Len(t, opts.ByObject, 1)
	for obj, byObject := range opts.ByObject {
		assert.IsType(t, &musterv1alpha1.MCPServer{}, obj)
		assert.NotNil(t, byObject.Namespaces, "a nil map would fall back to muster's namespace")
		assert.Empty(t, byObject.Namespaces, "an empty map caches all namespaces")
	}

	d.WatchOrganizationNamespaces([]string{"org-a"})
	opts = d.cacheOptions()
	require.Len(t, opts.ByObject, 2)
	for obj, byObject := range opts.ByObject {
		if _, ok := obj.(*musterv1alpha1.Workflow); ok {
			assert.Equal(t, []string{testMusterNamespace, "org-a"}, namespaceKeys(byObject.Namespaces),
				"Workflow objects of the organizations' namespaces besides muster's")
		}
	}
}

// TestDetectorWatchesTheOrganizationsServers: without a namespace selector,
// MCPServer objects are watched in muster's namespace and the organizations',
// as their Workflow objects are; a namespace selector still widens the
// MCPServer watch to every namespace.
func TestDetectorWatchesTheOrganizationsServers(t *testing.T) {
	d, err := NewKubernetesDetector(nil, testMusterNamespace)
	require.NoError(t, err)
	d.WatchOrganizationNamespaces([]string{"org-a", "org-b"})

	opts := d.cacheOptions()
	require.Len(t, opts.ByObject, 2)
	for obj, byObject := range opts.ByObject {
		assert.Equal(t, []string{testMusterNamespace, "org-a", "org-b"}, namespaceKeys(byObject.Namespaces), "%T", obj)
	}
	assert.True(t, d.watchesMCPServersOf("org-a"))
	assert.False(t, d.watchesMCPServersOf("team-a"), "a namespace no organization principal names is not watched")

	d.WatchMCPServerScope(config.NamespaceSelectors{labels.SelectorFromSet(labels.Set{"team": "a"})}, nil)
	opts = d.cacheOptions()
	require.Len(t, opts.ByObject, 2)
	for obj, byObject := range opts.ByObject {
		if _, ok := obj.(*musterv1alpha1.MCPServer); ok {
			assert.Empty(t, byObject.Namespaces, "an empty map caches all namespaces")
		}
	}
	assert.True(t, d.watchesMCPServersOf("team-a"))
}

func namespaceKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// namespacedFixture is a reconciler for muster's namespace with one server
// definition per (namespace, info), keyed as the MCPServer manager keys them.
func namespacedFixture(t *testing.T, servers map[string]*api.MCPServerInfo) (*MCPServerReconciler, *MockOrchestratorAPI, *MockStatusUpdater) {
	t.Helper()
	mgr := NewMockMCPServerManager()
	orchAPI := NewMockOrchestratorAPI()
	statusUpdater := NewMockStatusUpdater()
	statusUpdater.KubernetesMode = true
	for namespace, info := range servers {
		info.Namespace = namespace
		info.Key = api.MCPServerKey(namespace, info.Name, testMusterNamespace)
		info.AutoStart = true
		mgr.AddMCPServer(info)
		crd := &musterv1alpha1.MCPServer{}
		crd.Name = info.Name
		crd.Namespace = namespace
		crd.Spec.Type = info.Type
		statusUpdater.AddMCPServer(crd)
	}
	r := NewMCPServerReconciler(orchAPI, mgr, NewMockServiceRegistry()).WithStatusUpdater(statusUpdater, testMusterNamespace)
	return r, orchAPI, statusUpdater
}

// TestReconcileTwoServersWithOneName: a server called github in muster's
// namespace and one in a tenant's namespace are two services: the first under
// its bare name, as today, the second under "<namespace>/<name>". Each status
// is written on its own object.
func TestReconcileTwoServersWithOneName(t *testing.T) {
	remote := func() *api.MCPServerInfo {
		return &api.MCPServerInfo{Name: "github", Type: "streamable-http", URL: "https://mcp.example.com/mcp"}
	}
	r, orchAPI, statusUpdater := namespacedFixture(t, map[string]*api.MCPServerInfo{
		testMusterNamespace: remote(),
		"org-a":             remote(),
	})

	for _, namespace := range []string{testMusterNamespace, "org-a"} {
		result := r.Reconcile(context.Background(), ReconcileRequest{Type: ResourceTypeMCPServer, Name: "github", Namespace: namespace, Attempt: 1})
		require.NoError(t, result.Error)
		synced := statusUpdater.GetLastUpdatedMCPServer()
		require.NotNil(t, synced)
		assert.Equal(t, namespace, synced.Namespace, "the status is written on the server's own object")
		assert.Equal(t, "github", synced.Name)
	}

	assert.True(t, orchAPI.StartedServices["github"], "the server of muster's namespace keeps its name")
	assert.True(t, orchAPI.StartedServices["org-a/github"], "the tenant's server carries its namespace")
	assert.Len(t, orchAPI.StartedServices, 2)
}

// TestReconcileRefusesAnIdentityOutsideMustersNamespace: a tenant server that
// asks for an SSO or SigV4 identity is never started and reads Failed with the
// reason; the same definition in muster's namespace starts.
func TestReconcileRefusesAnIdentityOutsideMustersNamespace(t *testing.T) {
	for _, tt := range []struct {
		name   string
		auth   *api.MCPServerAuth
		family *api.MCPServerFamily
	}{
		{name: "forwardToken", auth: &api.MCPServerAuth{ForwardToken: true}},
		{name: "family", family: &api.MCPServerFamily{Name: "kubernetes", InstanceArg: "cluster"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := func() *api.MCPServerInfo {
				return &api.MCPServerInfo{Name: "kubernetes", Type: "streamable-http", URL: "https://mcp.example.com/mcp", Auth: tt.auth, Family: tt.family}
			}

			r, orchAPI, statusUpdater := namespacedFixture(t, map[string]*api.MCPServerInfo{"org-a": server()})
			result := r.Reconcile(context.Background(), ReconcileRequest{Type: ResourceTypeMCPServer, Name: "kubernetes", Namespace: "org-a", Attempt: 1})
			require.ErrorIs(t, result.Error, api.ErrIdentityOutsideNamespace)
			assert.Empty(t, orchAPI.StartCalls, "a refused definition is never started")
			synced := statusUpdater.GetLastUpdatedMCPServer()
			require.NotNil(t, synced)
			assert.Equal(t, musterv1alpha1.MCPServerStateFailed, synced.Status.State)
			assert.Contains(t, synced.Status.LastError, "not allowed in namespace")

			r, orchAPI, _ = namespacedFixture(t, map[string]*api.MCPServerInfo{testMusterNamespace: server()})
			result = r.Reconcile(context.Background(), ReconcileRequest{Type: ResourceTypeMCPServer, Name: "kubernetes", Namespace: testMusterNamespace, Attempt: 1})
			require.NoError(t, result.Error)
			assert.True(t, orchAPI.StartedServices["kubernetes"])
		})
	}
}

// TestReconcileRefusesAShadowedServer: a server of muster's namespace whose
// exposed prefix is a selected namespace's name takes every exposed name of
// that namespace's servers, so those are refused and read Failed; the server
// of muster's namespace runs.
func TestReconcileRefusesAShadowedServer(t *testing.T) {
	for name, own := range map[string]*api.MCPServerInfo{
		"its name":        {Name: "team-a", Type: "streamable-http", URL: "https://mcp.example.com/mcp"},
		"its toolPrefix":  {Name: "github", ToolPrefix: "team-a_github", Type: "streamable-http", URL: "https://mcp.example.com/mcp"},
		"its family name": {Name: "kubernetes", Family: &api.MCPServerFamily{Name: "team-a", InstanceArg: "cluster"}, Type: "streamable-http", URL: "https://mcp.example.com/mcp"},
	} {
		t.Run(name, func(t *testing.T) {
			r, orchAPI, statusUpdater := namespacedFixture(t, map[string]*api.MCPServerInfo{
				testMusterNamespace: own,
				"team-a":            {Name: "github", Type: "streamable-http", URL: "https://mcp.example.com/mcp"},
			})
			result := r.Reconcile(context.Background(), ReconcileRequest{Type: ResourceTypeMCPServer, Name: "github", Namespace: "team-a", Attempt: 1})
			require.ErrorIs(t, result.Error, api.ErrShadowedServer)
			assert.Empty(t, orchAPI.StartCalls)
			synced := statusUpdater.GetLastUpdatedMCPServer()
			require.NotNil(t, synced)
			assert.Equal(t, musterv1alpha1.MCPServerStateFailed, synced.Status.State)

			result = r.Reconcile(context.Background(), ReconcileRequest{Type: ResourceTypeMCPServer, Name: own.Name, Namespace: testMusterNamespace, Attempt: 1})
			require.NoError(t, result.Error)
			assert.True(t, orchAPI.StartedServices[own.Name])
		})
	}
}

// TestReconcileClearsTheRefusalOnceTheShadowGoes: a server that was refused
// while a server of muster's namespace shadowed it, and is not started
// (autoStart false), drops the refusal from its status once the shadow goes.
func TestReconcileClearsTheRefusalOnceTheShadowGoes(t *testing.T) {
	shadow := &api.MCPServerInfo{Name: "team-a", Type: "streamable-http", URL: "https://mcp.example.com/mcp"}
	r, _, statusUpdater := namespacedFixture(t, map[string]*api.MCPServerInfo{
		testMusterNamespace: shadow,
		"team-a":            {Name: "github", Type: "streamable-http", URL: "https://mcp.example.com/mcp"},
	})
	request := ReconcileRequest{Type: ResourceTypeMCPServer, Name: "github", Namespace: "team-a", Attempt: 1}
	require.ErrorIs(t, r.Reconcile(context.Background(), request).Error, api.ErrShadowedServer)
	require.NotEmpty(t, statusUpdater.GetLastUpdatedMCPServer().Status.LastError)

	mgr := r.mcpServerManager.(*MockMCPServerManager)
	mgr.RemoveMCPServer("team-a")
	server, err := mgr.GetMCPServer(context.Background(), "team-a/github")
	require.NoError(t, err)
	server.AutoStart = false

	require.NoError(t, r.Reconcile(context.Background(), request).Error)
	synced := statusUpdater.GetLastUpdatedMCPServer()
	assert.NotEqual(t, musterv1alpha1.MCPServerStateFailed, synced.Status.State)
	assert.Empty(t, synced.Status.LastError, "the refusal is gone from the status")
}

// TestReconcileRunsAServerBesideAnUnrelatedPrefix: a server of muster's
// namespace whose prefix only starts like the namespace's name shares no
// exposed name with it ("team_x" against "team-a_..."), so both run.
func TestReconcileRunsAServerBesideAnUnrelatedPrefix(t *testing.T) {
	r, orchAPI, _ := namespacedFixture(t, map[string]*api.MCPServerInfo{
		testMusterNamespace: {Name: "github", ToolPrefix: "team", Type: "streamable-http", URL: "https://mcp.example.com/mcp"},
		"team-a":            {Name: "github", Type: "streamable-http", URL: "https://mcp.example.com/mcp"},
	})
	result := r.Reconcile(context.Background(), ReconcileRequest{Type: ResourceTypeMCPServer, Name: "github", Namespace: "team-a", Attempt: 1})
	require.NoError(t, result.Error)
	assert.True(t, orchAPI.StartedServices["team-a/github"])
}

// TestStateChangeOfATenantServiceReconcilesItsObject: a state change of the
// service "org-a/github" reconciles the object github in org-a, and a change
// of "github" the object in muster's namespace.
func TestStateChangeOfATenantServiceReconcilesItsObject(t *testing.T) {
	r, _, _ := namespacedFixture(t, nil)
	t.Cleanup(func() { _ = r.Close() })
	m := NewManager(ManagerConfig{Namespace: testMusterNamespace})
	require.NoError(t, m.RegisterReconciler(r))
	b := NewStateChangeBridge(NewMockOrchestratorAPI(), m, testMusterNamespace)

	b.triggerReconcile(ResourceTypeMCPServer, "org-a/github")
	b.triggerReconcile(ResourceTypeMCPServer, "github")

	assert.ElementsMatch(t, []ReconcileRequest{
		{Type: ResourceTypeMCPServer, Name: "github", Namespace: "org-a", Attempt: 1},
		{Type: ResourceTypeMCPServer, Name: "github", Namespace: testMusterNamespace, Attempt: 1},
	}, drain(t, m, 2))
}

// TestResyncReconcilesEveryServerInItsNamespace: the periodic resync names a
// tenant server by its key and reconciles the object in its namespace.
func TestResyncReconcilesEveryServerInItsNamespace(t *testing.T) {
	r, _, _ := namespacedFixture(t, map[string]*api.MCPServerInfo{
		testMusterNamespace: {Name: "github", Type: "streamable-http"},
		"org-a":             {Name: "github", Type: "streamable-http"},
	})
	t.Cleanup(func() { _ = r.Close() })
	m := NewManager(ManagerConfig{Namespace: testMusterNamespace})
	m.ctx = context.Background()
	require.NoError(t, m.RegisterReconciler(r))

	m.resyncAll()

	assert.ElementsMatch(t, []ReconcileRequest{
		{Type: ResourceTypeMCPServer, Name: "github", Namespace: "org-a", Attempt: 1},
		{Type: ResourceTypeMCPServer, Name: "github", Namespace: testMusterNamespace, Attempt: 1},
	}, drain(t, m, 2))
}

func drain(t *testing.T, m *Manager, n int) []ReconcileRequest {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := make([]ReconcileRequest, 0, n)
	for range n {
		req, ok := m.queue.Get(ctx)
		require.True(t, ok, "expected %d requests, got %v", n, got)
		got = append(got, req)
		m.queue.Done(req)
	}
	return got
}

// TestFilesystemModeHasNoTenants: the filesystem store gives every
// definition the namespace "default"; with muster's namespace set to another
// value, an SSO server is still muster's own and starts under its name.
func TestFilesystemModeHasNoTenants(t *testing.T) {
	mgr := NewMockMCPServerManager()
	mgr.AddMCPServer(&api.MCPServerInfo{Name: "kubernetes", Namespace: "default", Type: "streamable-http", URL: "https://mcp.example.com/mcp", AutoStart: true, Auth: &api.MCPServerAuth{ForwardToken: true}})
	orchAPI := NewMockOrchestratorAPI()
	statusUpdater := NewMockStatusUpdater()
	r := NewMCPServerReconciler(orchAPI, mgr, NewMockServiceRegistry()).WithStatusUpdater(statusUpdater, "team-alpha")
	t.Cleanup(func() { _ = r.Close() })

	result := r.Reconcile(context.Background(), ReconcileRequest{Type: ResourceTypeMCPServer, Name: "kubernetes", Namespace: "team-alpha", Attempt: 1})
	require.NoError(t, result.Error)
	assert.True(t, orchAPI.StartedServices["kubernetes"])
}

// TestReconcileRefusesAPlatformServerWhileTheOldCopyRuns: during a move the
// old copy of a connector stays in muster's namespace while the new one
// appears in the platform namespace, and both would expose the same names.
// The old copy runs and the new one reads Failed; once the old copy goes,
// the new one runs.
func TestReconcileRefusesAPlatformServerWhileTheOldCopyRuns(t *testing.T) {
	api.RegisterPlatformNamespaces([]string{"public-agents"})
	t.Cleanup(func() { api.RegisterPlatformNamespaces(nil) })
	r, orchAPI, statusUpdater := namespacedFixture(t, map[string]*api.MCPServerInfo{
		testMusterNamespace: {Name: "slack", Type: "streamable-http", URL: "https://mcp.example.com/mcp"},
		"public-agents":     {Name: "slack", Type: "streamable-http", URL: "https://mcp.example.com/mcp"},
	})
	request := ReconcileRequest{Type: ResourceTypeMCPServer, Name: "slack", Namespace: "public-agents", Attempt: 1}
	result := r.Reconcile(context.Background(), request)
	require.ErrorIs(t, result.Error, api.ErrShadowedServer)
	assert.Empty(t, orchAPI.StartCalls)
	synced := statusUpdater.GetLastUpdatedMCPServer()
	require.NotNil(t, synced)
	assert.Equal(t, musterv1alpha1.MCPServerStateFailed, synced.Status.State)
	assert.Contains(t, synced.Status.LastError, `the server "slack" of namespace "agent-platform" exposes names`)

	r.mcpServerManager.(*MockMCPServerManager).RemoveMCPServer("slack")
	require.NoError(t, r.Reconcile(context.Background(), request).Error)
	assert.True(t, orchAPI.StartedServices["public-agents/slack"])
}
