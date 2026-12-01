package testing

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

// TestHarnessK8senv runs the harness's replicas, organizations and
// Kubernetes objects against one real k8senv control plane: the replicas'
// relays, the organizations' namespaces and the objects scenarios apply.
// Skipped without the k8senv tag and binaries (run via make test-envtest).
func TestHarnessK8senv(t *testing.T) {
	if reason := kubernetesModeUnavailableReason(); reason != "" {
		t.Skip(reason)
	}
	m := newK8senvTestManager(t)
	ctx := context.Background()
	configPath := t.TempDir()
	const instanceID = "test-harness-k8senv-1"
	require.NoError(t, m.startKubernetes(ctx, instanceID, configPath, &MusterPreConfiguration{Mode: ModeKubernetes}, m.logger))
	t.Cleanup(func() { m.stopKubernetes(instanceID, m.logger) })
	ns := m.kubernetesFor(instanceID).namespace

	t.Run("replica relay", func(t *testing.T) {
		relay, err := m.newReplicaRelay(ctx, instanceID, configPath, 1, 0, m.logger)
		require.NoError(t, err)
		require.FileExists(t, relay.kubeconfigPath)
		viaRelay, err := client.New(mustRESTConfigFromKubeconfig(t, relay.kubeconfigPath), client.Options{Scheme: m.controlPlane.client.Scheme()})
		require.NoError(t, err)
		var namespace corev1.Namespace
		require.NoError(t, viaRelay.Get(ctx, client.ObjectKey{Name: ns}, &namespace))

		require.NoError(t, m.SetReplicaAPIServerReachable(instanceID, 1, false))
		shortCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		require.Error(t, viaRelay.Get(shortCtx, client.ObjectKey{Name: ns}, &namespace), "replica 1 is cut off")
		require.True(t, m.kubernetesFor(instanceID).proxy.reachable(), "replica 0 keeps its relay")
		require.NoError(t, m.SetReplicaAPIServerReachable(instanceID, 1, true))
		require.NoError(t, viaRelay.Get(ctx, client.ObjectKey{Name: ns}, &namespace))
		require.ErrorContains(t, m.SetReplicaAPIServerReachable(instanceID, 2, false), "runs no replica 2")
	})

	t.Run("organizations", func(t *testing.T) {
		const orgInstance = "test-harness-orgs-1"
		cfg := withOrganizationDex(&MusterPreConfiguration{Mode: ModeKubernetes, InstanceEnvironment: InstanceEnvironment{Organizations: []OrganizationConfig{{Name: "team-a"}}}})
		m.mu.Lock()
		m.mockOAuthServers[orgInstance] = map[string]*mock.OAuthServer{organizationDexName: mock.NewOAuthServer(mock.OAuthServerConfig{Issuer: "https://dex.example.com", SignTokens: true})}
		m.mu.Unlock()
		require.NoError(t, m.registerPrincipals(orgInstance, cfg))
		require.NoError(t, m.startKubernetes(ctx, orgInstance, t.TempDir(), cfg, m.logger))
		released := false
		t.Cleanup(func() {
			if !released {
				m.stopKubernetes(orgInstance, m.logger)
			}
		})
		ik := m.kubernetesFor(orgInstance)
		require.Equal(t, []string{"org-team-a"}, ik.organizationNamespaces)

		var secret corev1.Secret
		require.NoError(t, m.controlPlane.client.Get(ctx, client.ObjectKey{Namespace: ik.namespace, Name: "team-a-principal"}, &secret), "the client Secret is in muster's namespace")
		require.Equal(t, "team-a-principal", string(secret.Data["client-id"]))
		require.Equal(t, m.organizationsFor(orgInstance).secrets["team-a"], string(secret.Data["client-secret"]))
		var ns corev1.Namespace
		require.NoError(t, m.controlPlane.client.Get(ctx, client.ObjectKey{Name: "org-team-a"}, &ns))

		heldCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		require.ErrorContains(t, m.acquireNamespace(heldCtx, "org-team-a"), "waiting for another scenario to release namespace org-team-a")

		leftover := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "left", Namespace: "org-team-a", Finalizers: []string{"muster.giantswarm.io/test"}}}
		require.NoError(t, m.controlPlane.client.Create(ctx, leftover))
		m.stopKubernetes(orgInstance, m.logger)
		released = true
		err := m.controlPlane.client.Get(ctx, client.ObjectKeyFromObject(leftover), &corev1.ConfigMap{})
		require.True(t, apierrors.IsNotFound(err), "the organization's namespace is emptied, finalizers too: %v", err)
		require.NoError(t, m.controlPlane.client.Get(ctx, client.ObjectKey{Name: "org-team-a"}, &ns), "the namespace stays for the next scenario")
		require.Nil(t, ns.DeletionTimestamp)
		againCtx, cancelAgain := context.WithTimeout(ctx, 2*time.Second)
		defer cancelAgain()
		require.NoError(t, m.acquireNamespace(againCtx, "org-team-a"), "and is free again")
		m.releaseNamespace(ctx, "org-team-a", m.logger)
	})

	t.Run("objects", func(t *testing.T) {
		gvk, namespaced, err := m.resolveKind("Lease.coordination.k8s.io")
		require.NoError(t, err)
		require.Equal(t, "Lease", gvk.Kind)
		require.True(t, namespaced)
		for _, kind := range []string{"", "mcpserver", "MCPServer", "mcpservers"} {
			gvk, _, err := m.resolveKind(kind)
			require.NoError(t, err, kind)
			require.Equal(t, "MCPServer", gvk.Kind, kind)
		}
		gvk, namespaced, err = m.resolveKind("namespace")
		require.NoError(t, err)
		require.Equal(t, "Namespace", gvk.Kind)
		require.False(t, namespaced)
		_, _, err = m.resolveKind("KindThatIsNot")
		require.ErrorContains(t, err, "serves no such kind")

		require.NoError(t, m.applyResources(ctx, instanceID, &MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{Resources: []ResourceConfig{
			{Manifest: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "seeded", "labels": map[string]interface{}{"suite": "harness"}}, "data": map[string]interface{}{"x": "1"}}},
		}}}, m.logger))
		got, err := m.GetObject(ctx, instanceID, objectRef{kind: "configmap", name: "seeded"})
		require.NoError(t, err)
		require.Equal(t, ns, got["metadata"].(map[string]interface{})["namespace"], "in the instance's namespace by default")

		applied, err := m.ApplyFile(ctx, instanceID, "fixtures/harness/configmaps.yaml", "")
		require.NoError(t, err)
		require.Len(t, applied, 2)
		require.Equal(t, []string{"harness-first", "harness-second"}, []string{applied[0].GetName(), applied[1].GetName()})

		replaced, err := m.ApplyObject(ctx, instanceID, map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "seeded"}, "data": map[string]interface{}{"x": "2"}}, "")
		require.NoError(t, err, "applying an existing object replaces it")
		require.Equal(t, "2", replaced.Object["data"].(map[string]interface{})["x"])

		items, err := m.ListObjects(ctx, instanceID, objectRef{kind: "ConfigMap"}, map[string]string{"suite": "harness"})
		require.NoError(t, err)
		require.Len(t, items, 2, "the replaced object lost its label")

		patched, err := m.PatchObject(ctx, instanceID, objectRef{kind: "ConfigMap", name: "harness-first"}, map[string]interface{}{"data": map[string]interface{}{"extra": "y"}})
		require.NoError(t, err)
		require.Equal(t, "1", patched["data"].(map[string]interface{})["order"], "a merge patch keeps the other fields")

		_, err = m.DeleteObject(ctx, instanceID, objectRef{kind: "ConfigMap", name: "harness-first"})
		require.NoError(t, err)
		_, err = m.GetObject(ctx, instanceID, objectRef{kind: "ConfigMap", name: "harness-first"})
		require.Error(t, err)

		elsewhere, err := m.ApplyObject(ctx, instanceID, map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "harness-elsewhere", "namespace": "default"}}, "")
		require.NoError(t, err)
		require.Equal(t, "default", elsewhere.GetNamespace())
		require.Len(t, m.kubernetesFor(instanceID).appliedElsewhere, 1, "deleted with the instance")
		m.deleteAppliedElsewhere(ctx, instanceID, m.kubernetesFor(instanceID), m.logger)
		_, err = m.GetObject(ctx, instanceID, objectRef{kind: "ConfigMap", name: "harness-elsewhere", namespace: "default"})
		require.Error(t, err)

		_, err = m.ApplyObject(ctx, instanceID, map[string]interface{}{"kind": "ConfigMap"}, "")
		require.ErrorContains(t, err, "needs apiVersion and kind")
		_, err = m.ApplyObject(ctx, instanceID, map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap"}, "")
		require.ErrorContains(t, err, "needs metadata.name")
		_, err = m.ApplyFile(ctx, instanceID, "fixtures/harness/none.yaml", "")
		require.ErrorContains(t, err, "no such file")
	})
}
