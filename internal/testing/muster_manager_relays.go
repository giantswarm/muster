package testing

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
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
// server (a partitioned replica), while the other replicas keep theirs.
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
