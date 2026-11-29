package testing

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

// TestDurableHarnessK8senv runs the durable-runs side of the harness against
// one real k8senv control plane: the replicas' relays and Lease handling,
// leader loss on a Lease the test writes itself (muster elects no leader
// yet), and the Kubernetes objects scenarios apply. Skipped without the
// k8senv tag and binaries (run via make test-envtest).
func TestDurableHarnessK8senv(t *testing.T) {
	if reason := kubernetesModeUnavailableReason(); reason != "" {
		t.Skip(reason)
	}
	m := newK8senvTestManager(t)
	ctx := context.Background()
	configPath := t.TempDir()
	const instanceID = "test-durable-harness-k8senv-1"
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

	t.Run("lease", func(t *testing.T) {
		_, found, err := m.leaseHolder(ctx, ns, DefaultLeaderLease)
		require.NoError(t, err)
		require.False(t, found)

		holder := "replica-1"
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: DefaultLeaderLease, Namespace: ns},
			Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder},
		}
		require.NoError(t, m.controlPlane.client.Create(ctx, lease))
		require.NoError(t, m.awaitLeaseHolder(ctx, ns, DefaultLeaderLease, "replica-1", m.logger), "the holder is seen at once")

		// The other replica takes the Lease once the holder is gone: the
		// test plays its leader election, a few reads after the kill.
		readsAfterKill := -1
		takeOver := func(ctx context.Context) {
			var current coordinationv1.Lease
			require.NoError(t, m.controlPlane.client.Get(ctx, client.ObjectKeyFromObject(lease), &current))
			next := "replica-0"
			current.Spec.HolderIdentity = &next
			require.NoError(t, m.controlPlane.client.Update(ctx, &current))
		}
		var events []string
		loss := leaderLoss{
			lease: DefaultLeaderLease,
			holder: func(ctx context.Context) (string, bool, error) {
				if readsAfterKill >= 0 {
					if readsAfterKill++; readsAfterKill == 3 {
						takeOver(ctx)
					}
				}
				return m.leaseHolder(ctx, ns, DefaultLeaderLease)
			},
			kill: func(_ context.Context, who string) error {
				events = append(events, "kill "+who)
				readsAfterKill = 0
				return nil
			},
			restart: func(_ context.Context, who string) error {
				events = append(events, "restart "+who)
				return nil
			},
			timeout: 30 * time.Second,
			poll:    10 * time.Millisecond,
		}
		oldLeader, newLeader, err := loss.run(ctx)
		require.NoError(t, err)
		require.Equal(t, "replica-1", oldLeader)
		require.Equal(t, "replica-0", newLeader)
		require.Equal(t, []string{"kill replica-1", "restart replica-1"}, events)

		instance := &MusterInstance{ID: instanceID, Namespace: ns, ReplicaID: "replica-0"}
		_, _, err = m.LoseLeader(ctx, instance, DefaultLeaderLease, m.logger)
		require.ErrorContains(t, err, "the instance runs one replica", "a single process has nobody to take over")
		instance.ReplicaID = "replica-9"
		_, _, err = m.LoseLeader(ctx, instance, DefaultLeaderLease, m.logger)
		require.ErrorContains(t, err, `held by "replica-0", which is no replica of this instance`)
		waitCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, m.awaitLeaseHolder(waitCtx, ns, DefaultLeaderLease, "replica-9", m.logger), context.DeadlineExceeded, "nobody takes the Lease for replica-9")
	})

	t.Run("organizations", func(t *testing.T) {
		const orgInstance = "test-durable-harness-orgs-1"
		cfg := withOrganizationDex(&MusterPreConfiguration{Mode: ModeKubernetes, DurableEnvironment: DurableEnvironment{Organizations: []OrganizationConfig{{Name: "bumblebee"}}}})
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
		require.Equal(t, []string{"org-bumblebee"}, ik.organizationNamespaces)

		var secret corev1.Secret
		require.NoError(t, m.controlPlane.client.Get(ctx, client.ObjectKey{Namespace: ik.namespace, Name: "bumblebee-principal"}, &secret), "the client Secret is in muster's namespace")
		require.Equal(t, "bumblebee-principal", string(secret.Data["client-id"]))
		require.Equal(t, m.organizationsFor(orgInstance).secrets["bumblebee"], string(secret.Data["client-secret"]))
		var ns corev1.Namespace
		require.NoError(t, m.controlPlane.client.Get(ctx, client.ObjectKey{Name: "org-bumblebee"}, &ns))

		heldCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		require.ErrorContains(t, m.acquireNamespace(heldCtx, "org-bumblebee"), "waiting for another scenario to release namespace org-bumblebee")

		leftover := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "left", Namespace: "org-bumblebee", Finalizers: []string{"muster.giantswarm.io/test"}}}
		require.NoError(t, m.controlPlane.client.Create(ctx, leftover))
		m.stopKubernetes(orgInstance, m.logger)
		released = true
		err := m.controlPlane.client.Get(ctx, client.ObjectKeyFromObject(leftover), &corev1.ConfigMap{})
		require.True(t, apierrors.IsNotFound(err), "the organization's namespace is emptied, finalizers too: %v", err)
		require.NoError(t, m.controlPlane.client.Get(ctx, client.ObjectKey{Name: "org-bumblebee"}, &ns), "the namespace stays for the next scenario")
		require.Nil(t, ns.DeletionTimestamp)
		againCtx, cancelAgain := context.WithTimeout(ctx, 2*time.Second)
		defer cancelAgain()
		require.NoError(t, m.acquireNamespace(againCtx, "org-bumblebee"), "and is free again")
		m.releaseNamespace(ctx, "org-bumblebee", m.logger)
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
		_, _, err = m.resolveKind("ProcedureRunThatIsNot")
		require.ErrorContains(t, err, "serves no such kind")

		require.NoError(t, m.applyResources(ctx, instanceID, &MusterPreConfiguration{DurableEnvironment: DurableEnvironment{Resources: []ResourceConfig{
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

		elsewhere, err := m.ApplyObject(ctx, instanceID, map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "durable-harness-elsewhere", "namespace": "default"}}, "")
		require.NoError(t, err)
		require.Equal(t, "default", elsewhere.GetNamespace())
		require.Len(t, m.kubernetesFor(instanceID).appliedElsewhere, 1, "deleted with the instance")
		m.deleteAppliedElsewhere(ctx, instanceID, m.kubernetesFor(instanceID), m.logger)
		_, err = m.GetObject(ctx, instanceID, objectRef{kind: "ConfigMap", name: "durable-harness-elsewhere", namespace: "default"})
		require.Error(t, err)

		_, err = m.ApplyObject(ctx, instanceID, map[string]interface{}{"kind": "ConfigMap"}, "")
		require.ErrorContains(t, err, "needs apiVersion and kind")
		_, err = m.ApplyObject(ctx, instanceID, map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap"}, "")
		require.ErrorContains(t, err, "needs metadata.name")
		_, err = m.ApplyFile(ctx, instanceID, "fixtures/harness/none.yaml", "")
		require.ErrorContains(t, err, "no such file")
	})
}
