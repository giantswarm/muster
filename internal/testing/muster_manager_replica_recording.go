package testing

import "strings"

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
