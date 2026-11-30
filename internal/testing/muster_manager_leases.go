package testing

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// replicaRelay is a further replica's own way to the API server: a relay a
// scenario can cut for that replica alone, and the kubeconfig pointing at it.
type replicaRelay struct {
	proxy          *tcpRelay
	proxyPort      int
	kubeconfigPath string
}

// newReplicaRelay gives replica index of a Kubernetes-mode instance its API
// server relay and kubeconfig (kubeconfig-replica-<index> beside the
// instance's), opened at once or after delay like the instance's own.
func (m *musterInstanceManager) newReplicaRelay(ctx context.Context, instanceID, configPath string, index int, delay time.Duration, logger TestLogger) (*replicaRelay, error) {
	ik, err := m.requireKubernetes(instanceID)
	if err != nil {
		return nil, err
	}
	what := "api server proxy of " + replicaName(index)
	proxy, port, err := m.newInstanceRelay(instanceID, what, m.controlPlane.apiServerAddr(), delay, logger)
	if err != nil {
		return nil, err
	}
	relay := &replicaRelay{proxy: proxy, proxyPort: port, kubeconfigPath: filepath.Join(configPath, "kubeconfig-"+replicaName(index))}
	m.mu.Lock()
	ik.replicaRelays = append(ik.replicaRelays, relay)
	m.mu.Unlock()

	kubeconfig, err := renderKubeconfig(m.controlPlane.config, "https://"+proxy.addr())
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(relay.kubeconfigPath, kubeconfig, 0o600); err != nil {
		return nil, fmt.Errorf("failed to write the kubeconfig of %s: %w", replicaName(index), err)
	}
	if delay <= 0 {
		return relay, proxy.open()
	}
	proxy.openAfter(ctx, delay, func(err error) {
		if err != nil {
			logger.Debug("⚠️  Delayed api server open for %s of %s failed: %v\n", replicaName(index), instanceID, err)
		}
	})
	return relay, nil
}

// replicaProxy returns the API server relay of replica index of instanceID.
func (m *musterInstanceManager) replicaProxy(instanceID string, index int) (*tcpRelay, error) {
	ik, err := m.requireKubernetes(instanceID)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if index == 0 {
		return ik.proxy, nil
	}
	if index < 0 || index > len(ik.replicaRelays) {
		return nil, fmt.Errorf("instance %s runs no replica %d", instanceID, index)
	}
	return ik.replicaRelays[index-1].proxy, nil
}

// SetReplicaAPIServerReachable closes or opens the API server relay of
// replica index alone: its process keeps running, cut off from the API
// server (a partitioned leader), while the other replicas keep theirs.
func (m *musterInstanceManager) SetReplicaAPIServerReachable(instanceID string, index int, reachable bool) error {
	proxy, err := m.replicaProxy(instanceID, index)
	if err != nil {
		return err
	}
	if reachable {
		return proxy.open()
	}
	proxy.close()
	return nil
}

// leaseHolder reads the holderIdentity of the Lease name in namespace:
// found is false when there is no such Lease, holder "" when nobody holds it.
func (m *musterInstanceManager) leaseHolder(ctx context.Context, namespace, name string) (holder string, found bool, err error) {
	var lease coordinationv1.Lease
	if err := m.controlPlane.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &lease); err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to read Lease %s/%s: %w", namespace, name, err)
	}
	if lease.Spec.HolderIdentity != nil {
		holder = *lease.Spec.HolderIdentity
	}
	return holder, true, nil
}

// leaseReadError is what a Lease wait returns when a read fails. Once ctx is
// done or its deadline has passed, the wait stopped: the context's error,
// the read's kept beside it. In that window client-go's rate limiter refuses
// the read before ctx.Done closes, with an error that does not wrap
// context.DeadlineExceeded. Before it, the read's error stands alone.
func leaseReadError(ctx context.Context, stopped string, err error) error {
	ended := ctx.Err()
	if deadline, ok := ctx.Deadline(); ended == nil && ok && !time.Now().Before(deadline) {
		ended = context.DeadlineExceeded
	}
	if ended == nil {
		return err
	}
	return fmt.Errorf("%s: %w (last read: %w)", stopped, ended, err)
}

// awaitLeaseHolder waits until want holds the Lease name in namespace. A
// muster without leader election creates no Lease: when none appears within
// leaseAppearGrace the wait ends without an error. A Lease that exists must
// be want's within leaseHoldTimeout.
func (m *musterInstanceManager) awaitLeaseHolder(ctx context.Context, namespace, name, want string, logger TestLogger) error {
	if namespace == "" || want == "" {
		return nil
	}
	stopped := fmt.Sprintf("stopped waiting for %s to hold Lease %s", want, name)
	start := time.Now()
	ticker := time.NewTicker(leasePollInterval)
	defer ticker.Stop()
	for {
		holder, found, err := m.leaseHolder(ctx, namespace, name)
		if err != nil {
			return leaseReadError(ctx, stopped, err)
		}
		elapsed := time.Since(start)
		switch {
		case found && holder == want:
			if m.debug {
				logger.Debug("👑 %s holds Lease %s after %s\n", want, name, elapsed.Round(time.Millisecond))
			}
			return nil
		case !found && elapsed >= leaseAppearGrace:
			if m.debug {
				logger.Debug("👑 No Lease %s in %s after %s: muster elects no leader; starting the other replicas\n", name, namespace, leaseAppearGrace)
			}
			return nil
		case found && elapsed >= leaseHoldTimeout:
			return fmt.Errorf("%s does not hold Lease %s after %s (holder: %q)", want, name, leaseHoldTimeout, holder)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", stopped, ctx.Err())
		case <-ticker.C:
		}
	}
}
