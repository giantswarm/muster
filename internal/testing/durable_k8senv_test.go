package testing

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
	m := newStorageTestManager(t)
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
		require.ErrorContains(t, m.awaitLeaseHolder(waitCtx, ns, DefaultLeaderLease, "replica-9", m.logger), "stopped waiting for replica-9 to hold Lease muster")
	})
}
