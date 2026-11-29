package testing

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// replicatedInstance is an instance record with two further replicas, as
// startFurtherReplicas leaves it.
func replicatedInstance() *MusterInstance {
	return &MusterInstance{
		ID: "inst", Port: 1000, MetricsPort: 1001, Endpoint: "http://localhost:1000/mcp",
		ConfigPath: "/cfg", ClockSocketPath: "/s0", ReplicaID: "replica-0", ClockOffset: time.Minute,
		Replicas: []*ReplicaInstance{
			{Index: 1, ID: "replica-1", Port: 1100, MetricsPort: 1101, Endpoint: "http://localhost:1100/mcp", ClockSocketPath: "/s1", KubeconfigPath: "/cfg/kubeconfig-replica-1"},
			{Index: 2, ID: "replica-2", Port: 1200, MetricsPort: 1201, Endpoint: "http://localhost:1200/mcp", ClockSocketPath: "/s2"},
		},
	}
}

func TestReplicaViewsCarryEachReplicasProcessAndTheInstancesConfiguration(t *testing.T) {
	inst := replicatedInstance()
	views := replicaViews(inst)
	require.Len(t, views, 3)
	require.Same(t, inst, views[0], "replica 0 is the instance itself")
	require.Equal(t, "inst/replica-1", views[1].ID, "a further replica is tracked under its process key")
	require.Equal(t, 1100, views[1].Port)
	require.Equal(t, "/s1", views[1].ClockSocketPath)
	require.Equal(t, "/cfg/kubeconfig-replica-1", views[1].KubeconfigPath)
	require.Equal(t, "/cfg", views[1].ConfigPath, "the configuration is the instance's")
	require.Equal(t, time.Minute, views[1].ClockOffset, "and so is the scenario's clock offset")
	require.Nil(t, views[1].Replicas)
	require.Equal(t, []string{"replica-0", "replica-1", "replica-2"}, replicaNames(views))

	spec := serveSpecOf(views[2])
	require.Equal(t, serveSpec{configPath: "/cfg", port: 1200, metricsPort: 1201, replicaID: "replica-2",
		timing: instanceTiming{clockSocket: "/s2", clockOffset: time.Minute}}, spec)

	views[1].Port, views[1].Endpoint, views[1].ReplicaID = 1300, "http://localhost:1300/mcp", "replica-1-upgraded"
	storeReplicaView(inst, 1, views[1])
	require.Equal(t, 1300, inst.Replicas[0].Port)
	require.Equal(t, "replica-1-upgraded", inst.Replicas[0].ID)
	storeReplicaView(inst, 0, inst) // a no-op for the instance itself

	index, ok := replicaIndexOf(inst, "replica-2")
	require.True(t, ok)
	require.Equal(t, 2, index)
	_, ok = replicaIndexOf(inst, "someone")
	require.False(t, ok)

	require.Equal(t, []string{"replica-0"}, replicaNames(replicaViews(&MusterInstance{ID: "fs"})), "filesystem mode names replica 0 by its index")
}

func TestLeaderEnvAndProcessKeys(t *testing.T) {
	require.Nil(t, leaderEnv(""))
	require.Equal(t, []string{
		"MUSTER_REPLICA_ID=replica-1",
		"MUSTER_LEADER_LEASE_DURATION=5s",
		"MUSTER_LEADER_RENEW_DEADLINE=3s",
		"MUSTER_LEADER_RETRY_PERIOD=1s",
	}, leaderEnv("replica-1"))
	require.Equal(t, "inst", processKey("inst", 0))
	require.Equal(t, "inst/replica-3", processKey("inst", 3))
	require.Equal(t, 1, instanceReplicaCount(nil))
	require.Equal(t, 1, instanceReplicaCount(&MusterPreConfiguration{}))
	require.Equal(t, 3, instanceReplicaCount(&MusterPreConfiguration{DurableEnvironment: DurableEnvironment{Replicas: 3}}))
}

func TestMergeReplicaLogsKeepsEveryReplicaUnderItsName(t *testing.T) {
	only := &InstanceLogs{Stdout: "a\n", Combined: "=== STDOUT ===\na\n"}
	require.Same(t, only, mergeReplicaLogs([]*InstanceLogs{only}))
	merged := mergeReplicaLogs([]*InstanceLogs{only, nil, {Stdout: "c\n", Stderr: "e\n", Combined: "c\ne\n"}})
	require.Equal(t, "a\n=== replica-2 ===\nc\n", merged.Stdout)
	require.Equal(t, "=== replica-2 ===\ne\n", merged.Stderr)
	require.Contains(t, merged.Combined, "=== replica-2 ===\nc\ne\n")
}

func TestStepReplicaIsChecked(t *testing.T) {
	require.NoError(t, validateStepReplica(TestStep{Tool: "core_service_list"}, 1))
	require.NoError(t, validateStepReplica(TestStep{Tool: "core_service_list", Replica: new(1)}, 2))
	require.ErrorContains(t, validateStepReplica(TestStep{Tool: "core_service_list", Replica: new(2)}, 2), "out of range: the instance runs 2")
	require.ErrorContains(t, validateStepReplica(TestStep{Tool: "core_service_list", Replica: new(-1)}, 2), "out of range")
	require.NoError(t, validateStepReplica(TestStep{Tool: TestToolGetCR, Replica: new(1)}, 2))
	require.ErrorContains(t, validateStepReplica(TestStep{Tool: TestToolWaitIdle, Replica: new(0)}, 2), "does not support step replica")

	base := "name: x\ncategory: behavioral\nconcept: workflow\n"
	_, err := loadScenarioText(t, base+"pre_configuration:\n  replicas: 2\nsteps:\n  - id: s\n    tool: core_service_list\n    expected: {success: true}\n")
	require.ErrorContains(t, err, "replicas needs mode: kubernetes")
	scenario, err := loadScenarioText(t, base+"pre_configuration:\n  mode: kubernetes\n  replicas: 2\nsteps:\n  - id: s\n    tool: core_service_list\n    replica: 1\n    expected: {success: true}\n")
	require.NoError(t, err, "a running scenario may run replicas and route a step to one")
	require.Equal(t, new(1), scenario.Steps[0].Replica)
	_, err = loadScenarioText(t, base+"steps:\n  - id: s\n    tool: core_service_list\n    replica: 1\n    expected: {success: true}\n")
	require.ErrorContains(t, err, "out of range: the instance runs 1")
}

func TestAdvanceReplicaClocksMovesEveryReplicaAndChecksTheyAgree(t *testing.T) {
	inst := replicatedInstance()
	var asked []string
	total, err := advanceReplicaClocks(inst, func(socket string) (time.Duration, error) {
		asked = append(asked, socket)
		return 2 * time.Minute, nil
	})
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, total)
	require.Equal(t, []string{"/s0", "/s1", "/s2"}, asked)

	_, err = advanceReplicaClocks(inst, func(socket string) (time.Duration, error) {
		if socket == "/s2" {
			return time.Hour, nil
		}
		return time.Minute, nil
	})
	require.ErrorContains(t, err, "clocks disagree")
	require.ErrorContains(t, err, "replica-2 at 1h0m0s")

	_, err = advanceReplicaClocks(inst, func(socket string) (time.Duration, error) { return 0, errors.New("gone") })
	require.ErrorContains(t, err, "replica-0: gone")

	inst.Replicas[1].ClockSocketPath = ""
	_, err = advanceReplicaClocks(inst, func(string) (time.Duration, error) { return 0, nil })
	require.ErrorContains(t, err, "replica-2 of instance inst has no clock control socket")
}

func TestWaitIdleWaitsForEveryReplica(t *testing.T) {
	idle := newFakeIdleEndpoint(t, func(int) string { return "ok idle" })
	busyFirst := newFakeIdleEndpoint(t, func(n int) string {
		if n < 3 {
			return "ok busy reconcile: 1 in flight"
		}
		return "ok idle"
	})
	sockets := map[string]string{"replica-0": idle.socket, "replica-1": busyFirst.socket}
	_, err := waitIdle(context.Background(), sockets, 10*time.Second, time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, 5, busyFirst.requests(), "idle only once replica 1 answered idle twice")

	stuck := newFakeIdleEndpoint(t, func(int) string { return "ok busy capability poll: 1 in flight" })
	_, err = waitIdle(context.Background(), map[string]string{"replica-0": idle.socket, "replica-1": stuck.socket}, 20*time.Millisecond, time.Millisecond)
	require.ErrorContains(t, err, "replica-1: capability poll: 1 in flight", "a busy replica is named")
}

func TestReplicaArgumentAndClients(t *testing.T) {
	inst := replicatedInstance()
	h := NewTestToolsHandler(nil, inst, false, NewSilentLogger(false, false))
	index, present, err := h.replicaArg(map[string]interface{}{})
	require.NoError(t, err)
	require.False(t, present)
	require.Equal(t, 0, index)
	index, present, err = h.replicaArg(map[string]interface{}{"replica": float64(2)})
	require.NoError(t, err)
	require.True(t, present)
	require.Equal(t, 2, index)
	_, _, err = h.replicaArg(map[string]interface{}{"replica": 3})
	require.ErrorContains(t, err, "out of range: the instance runs 3")
	_, _, err = h.replicaArg(map[string]interface{}{"replica": 1.5})
	require.ErrorContains(t, err, "whole number")
	_, _, err = h.replicaArg(map[string]interface{}{"replica": "1"})
	require.ErrorContains(t, err, "must be a number")
	target, err := h.replicaTarget(map[string]interface{}{"replica": 1})
	require.NoError(t, err)
	require.Equal(t, 1101, target.MetricsPort)

	client, err := h.ClientForReplica(context.Background(), 0)
	require.NoError(t, err)
	require.Nil(t, client, "replica 0 is the current client, none set here")
	_, err = h.ClientForReplica(context.Background(), 3)
	require.ErrorContains(t, err, "out of range")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = h.ClientForReplica(ctx, 1)
	require.ErrorContains(t, err, "connecting to replica-1 at http://localhost:1100/mcp")
}

func TestScrapeMetricsOfAReplica(t *testing.T) {
	inst := replicatedInstance()
	h := NewTestToolsHandler(nil, inst, false, NewSilentLogger(false, false))
	_, err := h.HandleTestTool(context.Background(), TestToolScrapeMetrics, map[string]interface{}{"replica": 5})
	require.ErrorContains(t, err, "out of range")
	_, err = h.HandleTestTool(context.Background(), TestToolScrapeMetrics, map[string]interface{}{"replica": 2})
	require.ErrorContains(t, err, "127.0.0.1:1201", "the scrape goes to replica 2's metrics port")
}

// TestReplicaResolverNamesTheProcessHoldingTheConnection: the mocks name the
// replica a request came from by the process that holds its socket.
func TestReplicaResolverNamesTheProcessHoldingTheConnection(t *testing.T) {
	if !peerProcessSupported {
		t.Skip("/proc is Linux-only; calls[].replica stays empty elsewhere")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	server := <-accepted
	defer func() { _ = server.Close() }()

	m := &musterInstanceManager{processes: map[string]*managedProcess{}, logger: NewSilentLogger(false, false)}
	self, err := os.FindProcess(os.Getpid())
	require.NoError(t, err)
	sleeper := exec.Command("sleep", "30")
	require.NoError(t, sleeper.Start())
	defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }()
	m.processes["inst"] = &managedProcess{cmd: &exec.Cmd{Process: sleeper.Process}, replicaID: "replica-0"}
	m.processes["inst/replica-1"] = &managedProcess{cmd: &exec.Cmd{Process: self}, replicaID: "replica-1"}
	m.processes["other"] = &managedProcess{cmd: &exec.Cmd{Process: self}, replicaID: "replica-9"}

	resolve := m.replicaResolver("inst")
	require.Equal(t, "replica-1", resolve(server.RemoteAddr().String()), "this process holds the client end")
	require.Equal(t, "", resolve("127.0.0.1:1"), "no socket has that end")
	require.Equal(t, "", resolve("not an address"))
	require.ElementsMatch(t, []string{"replica-0", "replica-1"}, func() []string {
		var ids []string
		for _, p := range m.instanceProcesses("inst") {
			ids = append(ids, p.replicaID)
		}
		return ids
	}())
}

func TestParseProcNetAddr(t *testing.T) {
	if !peerProcessSupported {
		t.Skip("Linux-only")
	}
	ip, port, ok := parseProcNetAddr("0100007F:1F90")
	require.True(t, ok)
	require.Equal(t, "127.0.0.1", ip.String())
	require.Equal(t, uint16(8080), port)
	ip, port, ok = parseProcNetAddr("00000000000000000000000001000000:0050")
	require.True(t, ok)
	require.Equal(t, "::1", ip.String())
	require.Equal(t, uint16(80), port)
	for _, bad := range []string{"", "zz:10", "0100007F", "0100:10", "0100007F:zz"} {
		_, _, ok = parseProcNetAddr(bad)
		require.False(t, ok, bad)
	}
}

func TestLeaseHoldGraceIsShorterThanItsTimeout(t *testing.T) {
	require.Less(t, leaseAppearGrace, leaseHoldTimeout)
	require.True(t, strings.HasPrefix(replicaName(0), "replica-"))
}
