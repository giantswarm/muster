package testing

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

// Environment a replica's muster serve process gets in Kubernetes mode: its
// identity, the holderIdentity of the Leases it takes, and leader election
// on wall time shortened from its production defaults, so a lost leader is
// replaced within seconds.
const (
	envReplicaID           = "MUSTER_REPLICA_ID"
	envLeaderLeaseDuration = "MUSTER_LEADER_LEASE_DURATION"
	envLeaderRenewDeadline = "MUSTER_LEADER_RENEW_DEADLINE"
	envLeaderRetryPeriod   = "MUSTER_LEADER_RETRY_PERIOD"

	harnessLeaseDuration = "5s"
	harnessRenewDeadline = "3s"
	harnessRetryPeriod   = "1s"
)

// DefaultLeaderLease is the Lease in muster's namespace whose holder runs
// the durable runs: the one replica 0 holds before the other replicas start,
// and test_lose_leader's default.
const DefaultLeaderLease = "muster"

const (
	// leaseAppearGrace is how long a starting instance waits for replica 0
	// to create the leader Lease before it starts the other replicas
	// anyway: a muster without leader election creates none.
	leaseAppearGrace = 5 * time.Second
	// leaseHoldTimeout bounds the wait for replica 0 to hold a Lease that
	// exists: a crashed holder's Lease expires after its lease duration.
	leaseHoldTimeout = 15 * time.Second
	// leasePollInterval is how often the harness reads a Lease it waits on.
	leasePollInterval = 100 * time.Millisecond
)

// ReplicaInstance is one of an instance's further muster serve processes
// (replica 1 onwards): on the instance's namespace, Postgres database,
// configuration and mocks, with ports, a clock control socket and an API
// server relay of its own.
type ReplicaInstance struct {
	// Index is the replica's number, the step field replica selects it by.
	Index int
	// ID is its MUSTER_REPLICA_ID, replica-<index> (the Lease holder name).
	ID string
	// Port and MetricsPort are its MCP and Prometheus ports; Endpoint is its
	// MCP endpoint URL.
	Port        int
	MetricsPort int
	Endpoint    string
	// Process is its running muster serve process; StartTime its start.
	Process   *os.Process
	StartTime time.Time
	// ClockSocketPath is its clock control socket.
	ClockSocketPath string
	// APIServerAddr is its API server relay; KubeconfigPath the kubeconfig
	// pointing at it.
	APIServerAddr  string
	KubeconfigPath string
	// ServeBinaryPath is the binary it runs, "" for the binary under test.
	ServeBinaryPath string
}

// instanceReplicaCount is the number of muster serve processes a
// pre-configuration asks for, 1 when it names none.
func instanceReplicaCount(config *MusterPreConfiguration) int {
	if config == nil || config.Replicas < 1 {
		return 1
	}
	return config.Replicas
}

// replicaName is the MUSTER_REPLICA_ID of replica index.
func replicaName(index int) string {
	return fmt.Sprintf("replica-%d", index)
}

// processKey is the key the manager tracks replica index's process under:
// the instance ID for replica 0, as for an instance without replicas.
func processKey(instanceID string, index int) string {
	if index == 0 {
		return instanceID
	}
	return instanceID + "/" + replicaName(index)
}

// leaderEnv returns the identity and leader-election environment of the
// replica with replicaID, none without one.
func leaderEnv(replicaID string) []string {
	if replicaID == "" {
		return nil
	}
	return []string{
		envReplicaID + "=" + replicaID,
		envLeaderLeaseDuration + "=" + harnessLeaseDuration,
		envLeaderRenewDeadline + "=" + harnessRenewDeadline,
		envLeaderRetryPeriod + "=" + harnessRetryPeriod,
	}
}

// serveSpec is everything startMusterProcess needs to start one muster serve
// process.
type serveSpec struct {
	configPath  string
	port        int
	metricsPort int
	timing      instanceTiming
	// kubeconfig is the kubeconfig the process reads; "" for the one in
	// configPath, when it exists.
	kubeconfig string
	// replicaID is its MUSTER_REPLICA_ID, "" for none.
	replicaID string
	// binary is the muster binary it runs, "" for the binary under test.
	binary string
}

// serveSpecOf is the spec that starts instance's process (or a replica
// view's) again on the same ports, environment and the scenario's offset.
func serveSpecOf(instance *MusterInstance) serveSpec {
	return serveSpec{
		configPath:  instance.ConfigPath,
		port:        instance.Port,
		metricsPort: instance.MetricsPort,
		timing: instanceTiming{
			intervals:   instance.Intervals,
			clockSocket: instance.ClockSocketPath,
			clockStart:  instance.ClockStart,
			clockOffset: instance.ClockOffset,
		},
		kubeconfig: instance.KubeconfigPath,
		replicaID:  instance.ReplicaID,
		binary:     instance.ServeBinaryPath,
	}
}

// replicaCount is how many muster serve processes instance runs.
func replicaCount(instance *MusterInstance) int {
	return 1 + len(instance.Replicas)
}

// replicaView returns replica index of instance as a MusterInstance: the
// instance itself for replica 0; for a further replica a copy carrying the
// replica's ports, endpoint, process, clock socket and kubeconfig and the
// instance's configuration, keyed by the replica's process key. Readiness,
// restarts and clock calls then work on a replica as on an instance;
// storeReplicaView copies what they changed back.
func replicaView(instance *MusterInstance, index int) *MusterInstance {
	if index == 0 {
		return instance
	}
	r := instance.Replicas[index-1]
	view := *instance
	view.ID = processKey(instance.ID, index)
	view.Port, view.MetricsPort, view.Endpoint = r.Port, r.MetricsPort, r.Endpoint
	view.Process, view.StartTime = r.Process, r.StartTime
	view.ClockSocketPath = r.ClockSocketPath
	view.APIServerAddr, view.KubeconfigPath = r.APIServerAddr, r.KubeconfigPath
	view.ReplicaID, view.ServeBinaryPath = r.ID, r.ServeBinaryPath
	view.Replicas, view.Logs = nil, nil
	return &view
}

// storeReplicaView copies what a restart or an upgrade changed on a replica
// view back to the instance's record of the replica.
func storeReplicaView(instance *MusterInstance, index int, view *MusterInstance) {
	if index == 0 {
		return
	}
	r := instance.Replicas[index-1]
	r.Port, r.MetricsPort, r.Endpoint = view.Port, view.MetricsPort, view.Endpoint
	r.Process, r.StartTime = view.Process, view.StartTime
	r.ClockSocketPath = view.ClockSocketPath
	r.ID, r.ServeBinaryPath = view.ReplicaID, view.ServeBinaryPath
}

// replicaViews returns a view of every replica of instance, replica 0 first.
func replicaViews(instance *MusterInstance) []*MusterInstance {
	views := make([]*MusterInstance, replicaCount(instance))
	for i := range views {
		views[i] = replicaView(instance, i)
	}
	return views
}

// replicaIndexOf returns the index of the replica of instance whose
// MUSTER_REPLICA_ID is id.
func replicaIndexOf(instance *MusterInstance, id string) (int, bool) {
	for i, view := range replicaViews(instance) {
		if view.ReplicaID == id {
			return i, true
		}
	}
	return 0, false
}

// startFurtherReplicas starts replica 1 onwards of an instance whose
// pre-configuration asks for replicas: once replica 0 is ready and, when it
// creates the leader Lease, holds it, each further replica gets its
// ports, clock socket and API server relay and starts, ready before the
// next. A no-op for a single process.
func (m *musterInstanceManager) startFurtherReplicas(ctx context.Context, instance *MusterInstance, config *MusterPreConfiguration, logger TestLogger) error {
	count := instanceReplicaCount(config)
	if count <= 1 {
		return nil
	}
	if err := m.WaitForReady(ctx, instance, logger); err != nil {
		return fmt.Errorf("replica 0 not ready: %w", err)
	}
	if err := m.awaitLeaseHolder(ctx, instance.Namespace, DefaultLeaderLease, instance.ReplicaID, logger); err != nil {
		return err
	}
	var delay time.Duration
	if config.APIServer != nil {
		delay = config.APIServer.ReachableAfter
	}
	for index := 1; index < count; index++ {
		if err := m.startReplica(ctx, instance, index, delay, logger); err != nil {
			return fmt.Errorf("replica %d: %w", index, err)
		}
	}
	return nil
}

// startReplica adds replica index to instance and starts it, ready when it
// returns.
func (m *musterInstanceManager) startReplica(ctx context.Context, instance *MusterInstance, index int, apiServerDelay time.Duration, logger TestLogger) error {
	key := processKey(instance.ID, index)
	port, err := m.findAvailablePort(instance.ID, logger)
	if err != nil {
		return fmt.Errorf("failed to find available port: %w", err)
	}
	metricsPort, err := m.findAvailablePort(instance.ID, logger)
	if err != nil {
		m.releasePort(port, instance.ID, logger)
		return fmt.Errorf("failed to find available metrics port: %w", err)
	}
	relay, err := m.newReplicaRelay(ctx, instance.ID, instance.ConfigPath, index, apiServerDelay, logger)
	if err != nil {
		m.releasePort(port, instance.ID, logger)
		m.releasePort(metricsPort, instance.ID, logger)
		return err
	}
	replica := &ReplicaInstance{
		Index:           index,
		ID:              replicaName(index),
		Port:            port,
		MetricsPort:     metricsPort,
		Endpoint:        fmt.Sprintf("http://localhost:%d/mcp", port),
		ClockSocketPath: clockSocketPath(m.tempDir, port),
		APIServerAddr:   relay.proxy.addr(),
		KubeconfigPath:  relay.kubeconfigPath,
		ServeBinaryPath: instance.ServeBinaryPath,
	}
	instance.Replicas = append(instance.Replicas, replica)
	view := replicaView(instance, index)

	// The process outlives the step or the setup that started it, as
	// replica 0's does: DestroyInstance ends it.
	proc, err := m.startMusterProcess(context.WithoutCancel(ctx), serveSpecOf(view), logger)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.processes[key] = proc
	m.mu.Unlock()
	replica.Process, replica.StartTime = proc.cmd.Process, time.Now()
	view.Process, view.StartTime = replica.Process, replica.StartTime

	if m.debug {
		logger.Debug("👥 Started %s of %s on port %d (PID %d)\n", replica.ID, instance.ID, port, proc.cmd.Process.Pid)
	}
	if err := m.WaitForReady(ctx, view, logger); err != nil {
		return fmt.Errorf("not ready: %w", err)
	}
	return nil
}

// stopFurtherReplicas stops replica 1 onwards of instance gracefully and
// releases their ports; their API server relays go with stopKubernetes. It
// returns their captured output, replica by replica.
func (m *musterInstanceManager) stopFurtherReplicas(instance *MusterInstance, logger TestLogger) []*InstanceLogs {
	var logs []*InstanceLogs
	for index := 1; index < replicaCount(instance); index++ {
		key := processKey(instance.ID, index)
		m.mu.Lock()
		proc := m.processes[key]
		delete(m.processes, key)
		m.mu.Unlock()
		if proc != nil {
			if err := m.gracefulShutdown(proc, key, logger); err != nil && m.debug {
				logger.Debug("⚠️  Graceful shutdown of %s failed: %v\n", key, err)
			}
			proc.logCapture.close()
			logs = append(logs, proc.logCapture.getLogs())
		}
		r := instance.Replicas[index-1]
		m.releasePort(r.Port, instance.ID, logger)
		m.releasePort(r.MetricsPort, instance.ID, logger)
	}
	return logs
}

// replicaLogs returns the output captured so far of every replica of
// instance, replica 0 first; nil entries for replicas without a process.
func (m *musterInstanceManager) replicaLogs(instance *MusterInstance) []*InstanceLogs {
	m.mu.RLock()
	defer m.mu.RUnlock()
	logs := make([]*InstanceLogs, replicaCount(instance))
	for index := range logs {
		if proc := m.processes[processKey(instance.ID, index)]; proc != nil && proc.logCapture != nil {
			logs[index] = proc.logCapture.getLogs()
		}
	}
	return logs
}

// mergeReplicaLogs joins the output of several replicas into one log, replica
// 0's first and each further replica's under a header naming it, so
// instance_logs expectations judge what every replica logged.
func mergeReplicaLogs(logs []*InstanceLogs) *InstanceLogs {
	if len(logs) == 1 {
		return logs[0]
	}
	var stdout, stderr, combined strings.Builder
	for index, l := range logs {
		if l == nil {
			continue
		}
		if index > 0 {
			header := fmt.Sprintf("=== %s ===\n", replicaName(index))
			stdout.WriteString(header)
			stderr.WriteString(header)
			combined.WriteString("\n" + header)
		}
		stdout.WriteString(l.Stdout)
		stderr.WriteString(l.Stderr)
		combined.WriteString(l.Combined)
	}
	return &InstanceLogs{Stdout: stdout.String(), Stderr: stderr.String(), Combined: combined.String()}
}

// InstanceLogsNow returns what every replica of instance logged so far, as
// one log.
func (m *musterInstanceManager) InstanceLogsNow(instance *MusterInstance) *InstanceLogs {
	logs := m.replicaLogs(instance)
	if logs[0] == nil {
		return nil
	}
	return mergeReplicaLogs(logs)
}

// replicaResolver returns the function the mocks of an instance with
// replicas name the replica of a request with: the process of the instance
// that holds the request's TCP connection (found through /proc), by its
// MUSTER_REPLICA_ID; "" when none does or the platform cannot tell.
func (m *musterInstanceManager) replicaResolver(instanceID string) func(remoteAddr string) string {
	return func(remoteAddr string) string {
		inode, ok := socketInode(remoteAddr)
		if !ok {
			return ""
		}
		for _, p := range m.instanceProcesses(instanceID) {
			if processHoldsSocket(p.pid, inode) {
				return p.replicaID
			}
		}
		return ""
	}
}

// instanceProcess is a running muster serve process of an instance.
type instanceProcess struct {
	pid       int
	replicaID string
}

// instanceProcesses returns every muster serve process of instanceID: its
// replicas', and during an upgrade the new process next to the old.
func (m *musterInstanceManager) instanceProcesses(instanceID string) []instanceProcess {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var procs []instanceProcess
	for key, proc := range m.processes {
		if (key != instanceID && !strings.HasPrefix(key, instanceID+"/")) || proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
			continue
		}
		procs = append(procs, instanceProcess{pid: proc.cmd.Process.Pid, replicaID: proc.replicaID})
	}
	return procs
}

// recordReplicasOnMocks makes every mock MCP server of instanceID record
// which replica each request came from.
func (m *musterInstanceManager) recordReplicasOnMocks(instanceID string) {
	resolve := m.replicaResolver(instanceID)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, srv := range m.mockHTTPServers[instanceID] {
		srv.SetReplicaResolver(resolve)
	}
	for _, srv := range m.protectedMCPServers[instanceID] {
		srv.SetReplicaResolver(resolve)
	}
}
