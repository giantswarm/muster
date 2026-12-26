package testing

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/muster/v5/internal/listenfds"
	"github.com/giantswarm/muster/v5/internal/netdiag"
	"github.com/giantswarm/muster/v5/internal/testing/mock"
	"github.com/giantswarm/muster/v5/internal/toolset"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"github.com/mark3labs/mcp-go/mcp"
	"gopkg.in/yaml.v3"
)

const (
	keyEnabled = "enabled"
	keyIssuer  = "issuer"
	// Keys of the CR-shaped definitions the harness renders.
	keyAPIVersion = "apiVersion"
	keyMetadata   = "metadata"
	keyNamespace  = "namespace"
	kindMCPServer = "MCPServer"
	// musterAPIVersion is the apiVersion of every definition the harness writes.
	musterAPIVersion = "muster.giantswarm.io/v1alpha1"
)

// toStringMap converts an interface{} to map[string]interface{}.
// This handles both map[string]interface{} and map[interface{}]interface{}
// (which is common when parsing YAML).
// Returns nil, false if the conversion is not possible.
func toStringMap(v interface{}) (map[string]interface{}, bool) {
	if v == nil {
		return nil, false
	}
	if m, ok := v.(map[string]interface{}); ok {
		return m, true
	}
	if m, ok := v.(map[interface{}]interface{}); ok {
		result := make(map[string]interface{})
		for key, val := range m {
			if keyStr, ok := key.(string); ok {
				result[keyStr] = val
			}
		}
		return result, true
	}
	return nil, false
}

// logCapture captures stdout and stderr from a process
type logCapture struct {
	// prior holds the output of the process's earlier lives when the
	// instance was restarted (RestartInstance); getLogs puts it first so a
	// scenario's instance_logs see one continuous log.
	prior        *InstanceLogs
	stdoutBuf    *bytes.Buffer
	stderrBuf    *bytes.Buffer
	stdoutReader *io.PipeReader
	stderrReader *io.PipeReader
	stdoutWriter *io.PipeWriter
	stderrWriter *io.PipeWriter
	wg           sync.WaitGroup
	mu           sync.RWMutex
}

// newLogCapture creates a new log capture instance
func newLogCapture() *logCapture {
	lc := &logCapture{
		stdoutBuf: &bytes.Buffer{},
		stderrBuf: &bytes.Buffer{},
	}

	lc.stdoutReader, lc.stdoutWriter = io.Pipe()
	lc.stderrReader, lc.stderrWriter = io.Pipe()

	// Start goroutines to capture output
	lc.wg.Add(2)
	go lc.captureOutput(lc.stdoutReader, lc.stdoutBuf)
	go lc.captureOutput(lc.stderrReader, lc.stderrBuf)

	return lc
}

// captureOutput captures output from a reader to a buffer.
//
// It uses a bufio.Reader rather than a bufio.Scanner because a Scanner aborts
// on any line longer than its token limit (64 KiB by default). When that
// happens the goroutine stops draining the io.Pipe, the subprocess blocks on
// its next write, and the whole instance deadlocks. A debug-level log line
// carrying a large workflow result easily exceeds that limit, so reading
// length-unbounded lines keeps the subprocess from ever stalling on output.
func (lc *logCapture) captureOutput(reader io.Reader, buffer *bytes.Buffer) {
	defer lc.wg.Done()

	br := bufio.NewReader(reader)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			lc.mu.Lock()
			buffer.WriteString(line)
			lc.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// close closes the capture pipes and waits for completion
func (lc *logCapture) close() {
	_ = lc.stdoutWriter.Close()
	_ = lc.stderrWriter.Close()
	lc.wg.Wait()
}

// setPrior records the output of the process's earlier lives; getLogs
// returns it ahead of the current life's output.
func (lc *logCapture) setPrior(prior *InstanceLogs) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	lc.prior = prior
}

// getLogs returns the captured logs
func (lc *logCapture) getLogs() *InstanceLogs {
	lc.mu.RLock()
	defer lc.mu.RUnlock()

	stdout := lc.stdoutBuf.String()
	stderr := lc.stderrBuf.String()
	if lc.prior != nil {
		stdout = lc.prior.Stdout + stdout
		stderr = lc.prior.Stderr + stderr
	}

	// Create combined log with simple interleaving
	combined := ""
	if stdout != "" {
		combined += "=== STDOUT ===\n" + stdout
	}
	if stderr != "" {
		if combined != "" {
			combined += "\n"
		}
		combined += "=== STDERR ===\n" + stderr
	}

	return &InstanceLogs{
		Stdout:   stdout,
		Stderr:   stderr,
		Combined: combined,
	}
}

// managedProcess represents a managed muster process with its command and log capture.
//
// A single goroutine owns cmd.Wait(): it stores the result in waitErr and closes
// exited. Other goroutines (WaitForReady, gracefulShutdown) observe termination
// by selecting on exited instead of calling cmd.Wait() themselves, which would
// panic with "Wait was already called".
type managedProcess struct {
	cmd        *exec.Cmd
	logCapture *logCapture
	exited     chan struct{} // closed once the process has exited
	waitErr    error         // result of cmd.Wait(); read only after exited is closed
	replicaID  string        // its MUSTER_REPLICA_ID, "" for none
}

// defaultReadinessTimeout bounds how long WaitForReady waits for an instance's
// expected resources (tools, workflows, MCP servers) after its aggregator is
// reachable. Overridable per run via --readiness-timeout: on contended machines
// (CI at high --parallel) startup can legitimately exceed this default.
const defaultReadinessTimeout = 15 * time.Second

// musterInstanceManager implements the MusterInstanceManager interface
type musterInstanceManager struct {
	debug            bool
	basePort         int
	tempDir          string
	processes        map[string]*managedProcess // Track processes by instance ID
	mu               sync.RWMutex
	logger           TestLogger
	keepTempConfig   bool
	readinessTimeout time.Duration

	// Port reservation system for thread-safe parallel execution
	portMu        sync.Mutex     // Protects port allocation
	reservedPorts map[int]string // port -> instanceID mapping

	// reservedListeners holds the probe listener for each reserved port open
	// until muster serve is about to bind it. Keeping the socket bound prevents
	// the OS from handing the freed port to an ephemeral listener (e.g. a mock
	// server's net.Listen(":0")) while the instance finishes its setup, which
	// would otherwise make muster serve fail to bind. Protected by portMu.
	reservedListeners map[int]net.Listener

	// reservedGuards holds, for every reserved port, a second listener bound to
	// portGuardHost:<port> for the whole lifetime of the reservation — across
	// the exec window that closing the probe listener opens, and until
	// releasePort. Linux bind-conflict rules make that guard reject every
	// wildcard bind on the port, which is exactly what the kernel's ephemeral
	// port search performs for net.Listen(":0") and connect(), while a bind to
	// the distinct address 127.0.0.1:<port> — the one muster serve uses for
	// both its aggregator and its Prometheus exporter — still succeeds. It also
	// keeps a second harness on the same base port from reserving the port.
	// Empty when portGuards is false. Protected by portMu.
	reservedGuards map[int]net.Listener

	// portGuards reports whether guard listeners are in use; see
	// portGuardsSupported.
	portGuards bool

	// ephemeralLow/ephemeralHigh describe the OS ephemeral port range. Ports in
	// this range are preferred-against when allocating instance ports: there is
	// an unavoidable window between closing the reserved probe listener and
	// muster serve binding the port (exec plus process startup, see
	// startMusterProcess), and during it the OS can hand that exact port to a
	// concurrent net.Listen(":0") (a mock server) or connect() (any client).
	// Where guard listeners are unavailable, allocating outside the ephemeral
	// range is the only defense; with guards it is a cheap extra layer.
	ephemeralLow  int
	ephemeralHigh int

	// Mock HTTP server tracking for URL-based mock MCP servers
	mockHTTPServers map[string]map[string]*mock.HTTPServer // instanceID -> serverName -> server

	// Mock OAuth server tracking
	mockOAuthServers map[string]map[string]*mock.OAuthServer // instanceID -> serverName -> server

	// Protected MCP server tracking (OAuth-protected mock MCP servers)
	protectedMCPServers map[string]map[string]*mock.ProtectedMCPServer // instanceID -> serverName -> server

	// scenarioClocks are the instances' clocks the mock MCP servers record
	// calls on, by instance ID (see scenarioClockFor).
	scenarioClocks map[string]*scenarioClock

	// Valkey stand-ins for instances with storage type valkey, by instance ID.
	valkeys map[string]*instanceValkey

	// controlPlane is the run's API server for Kubernetes-mode instances,
	// started on the first of them; kubernetes holds what each such instance
	// owns on it (namespace, proxy, kubeconfig), by instance ID.
	controlPlane *controlPlane
	kubernetes   map[string]*instanceKubernetes

	// postgres is the run's Postgres server for instances with
	// pre_configuration.postgres, started (or connected to) on the first of
	// them, and the database each such instance owns on it.
	postgres *postgresServer

	// serveBinary is the muster binary every instance of the run serves
	// with, resolved once on first use (see ServeBinary).
	serveBinaryOnce sync.Once
	serveBinary     ServeBinary
	serveBinaryErr  error

	// upgradeFromPath is the binary upgrade_from: previous starts on (muster
	// test --upgrade-from); selfUpgrade the checkout built once per run with
	// a lower version for upgrade_from: self.
	upgradeFromPath string
	selfUpgradeOnce sync.Once
	selfUpgrade     ServeBinary
	selfUpgradeErr  error

	// organizations are the instances' organizations (their principals'
	// secrets), by instance ID; namespaceHolds the organization namespaces
	// an instance holds while it runs, shared by name across the run.
	organizations  map[string]*instanceOrganizations
	namespaceHolds map[string]chan struct{}

	// objectKinds maps discovered resource names to their preferred kinds.
	objectKinds map[string]schema.GroupVersionKind
}

// NewMusterInstanceManagerWithLogger creates a new muster instance manager with custom logger
func NewMusterInstanceManagerWithLogger(debug bool, basePort int, logger TestLogger) (MusterInstanceManager, error) {
	return NewMusterInstanceManagerWithConfig(debug, basePort, logger, false, 0)
}

// NewMusterInstanceManagerWithConfig creates a new muster instance manager with custom logger and config options.
// A readinessTimeout of zero (or negative) selects defaultReadinessTimeout.
func NewMusterInstanceManagerWithConfig(debug bool, basePort int, logger TestLogger, keepTempConfig bool, readinessTimeout time.Duration) (MusterInstanceManager, error) {
	if err := ValidateBasePort(basePort); err != nil {
		return nil, err
	}

	// Create temporary directory for test configurations
	tempDir, err := os.MkdirTemp("", "muster-test-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp directory: %w", err)
	}

	ephemeralLow, ephemeralHigh := detectEphemeralPortRange()

	if readinessTimeout <= 0 {
		readinessTimeout = defaultReadinessTimeout
	}

	return &musterInstanceManager{
		debug:               debug,
		basePort:            basePort,
		tempDir:             tempDir,
		processes:           make(map[string]*managedProcess),
		logger:              logger,
		keepTempConfig:      keepTempConfig,
		readinessTimeout:    readinessTimeout,
		reservedPorts:       make(map[int]string),
		reservedListeners:   make(map[int]net.Listener),
		reservedGuards:      make(map[int]net.Listener),
		portGuards:          portGuardsSupported(),
		ephemeralLow:        ephemeralLow,
		ephemeralHigh:       ephemeralHigh,
		mockHTTPServers:     make(map[string]map[string]*mock.HTTPServer),
		mockOAuthServers:    make(map[string]map[string]*mock.OAuthServer),
		protectedMCPServers: make(map[string]map[string]*mock.ProtectedMCPServer),
		valkeys:             make(map[string]*instanceValkey),
		controlPlane:        &controlPlane{},
		kubernetes:          make(map[string]*instanceKubernetes),
		postgres:            newPostgresServer(os.Getenv(PostgresDSNEnv)),
	}, nil
}

// CreateInstance creates a new muster serve instance with the given configuration.
// The logger parameter allows scenario-specific logging with prefixes for parallel execution.
func (m *musterInstanceManager) CreateInstance(ctx context.Context, scenarioName string, config *MusterPreConfiguration, logger TestLogger) (*MusterInstance, error) {
	// Use provided logger or fall back to manager's logger
	if logger == nil {
		logger = m.logger
	}

	// Generate unique instance ID
	instanceID := fmt.Sprintf("test-%s-%d", sanitizeFileName(scenarioName), time.Now().UnixNano())

	// Organizations sign in at muster's mock Dex, added when the scenario
	// declares none.
	config = withOrganizationDex(config)

	// Find available port (with atomic reservation)
	port, err := m.findAvailablePort(instanceID, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to find available port: %w", err)
	}

	// A second reserved port for the instance's Prometheus /metrics endpoint,
	// so scenarios can assert on exported metrics (see test_scrape_metrics).
	// Reserved through the same allocator as the MCP port, so parallel
	// instances cannot collide on it.
	metricsPort, err := m.findAvailablePort(instanceID, logger)
	if err != nil {
		m.releasePort(port, instanceID, logger)
		return nil, fmt.Errorf("failed to find available metrics port: %w", err)
	}

	// releasePorts hands both reservations back. Used by every cleanup path
	// from here on; the MkdirAll failure below previously leaked the MCP port.
	releasePorts := func() {
		m.releasePort(port, instanceID, logger)
		m.releasePort(metricsPort, instanceID, logger)
	}

	// Create instance configuration directory
	configPath := filepath.Join(m.tempDir, instanceID)
	if err := os.MkdirAll(configPath, 0755); err != nil { //nolint:gosec
		releasePorts()
		return nil, fmt.Errorf("failed to create config directory: %w", err)
	}

	if m.debug {
		logger.Debug("🏗️  Creating muster instance %s with config at %s\n", instanceID, configPath)
	}

	// Start mock OAuth servers FIRST (before HTTP servers, as they may depend on OAuth)
	mockOAuthServerInfo, err := m.startMockOAuthServers(ctx, instanceID, config, logger)
	if err != nil {
		releasePorts()
		_ = os.RemoveAll(configPath)
		return nil, fmt.Errorf("failed to start mock OAuth servers: %w", err)
	}
	if err := m.registerPrincipals(instanceID, config); err != nil {
		m.stopMockOAuthServers(ctx, instanceID, logger)
		releasePorts()
		_ = os.RemoveAll(configPath)
		return nil, err
	}

	// Start mock HTTP servers for URL-based mock MCP servers BEFORE generating config files
	// Pass OAuth server info so protected MCP servers can reference them
	mockHTTPServerInfo, err := m.startMockHTTPServersWithOAuth(ctx, instanceID, configPath, port, config, mockOAuthServerInfo, logger)
	if err != nil {
		m.stopMockOAuthServers(ctx, instanceID, logger)
		releasePorts()
		_ = os.RemoveAll(configPath)
		return nil, fmt.Errorf("failed to start mock HTTP servers: %w", err)
	}

	// With replicas the mocks record which one each request came from.
	if instanceReplicaCount(config) > 1 {
		m.recordReplicasOnMocks(instanceID)
	}
	// A server with a principal audience checks the principal's token.
	if err := m.verifyPrincipalsOnMocks(instanceID, config); err != nil {
		m.stopMockHTTPServers(ctx, instanceID, logger)
		m.stopMockOAuthServers(ctx, instanceID, logger)
		releasePorts()
		_ = os.RemoveAll(configPath)
		return nil, err
	}

	// The Valkey stand-in comes before the configuration, which names its
	// address, and before the process, whose start a start_delay is measured
	// from.
	if err := m.startValkey(ctx, instanceID, config, logger); err != nil {
		m.stopMockHTTPServers(ctx, instanceID, logger)
		m.stopMockOAuthServers(ctx, instanceID, logger)
		releasePorts()
		_ = os.RemoveAll(configPath)
		return nil, err
	}

	// cleanupSetup undoes everything CreateInstance started so far; used by
	// every failure path from here on.
	cleanupSetup := func() {
		m.stopPostgres(instanceID, logger)
		m.stopKubernetes(instanceID, logger)
		m.stopMockHTTPServers(ctx, instanceID, logger)
		m.stopMockOAuthServers(ctx, instanceID, logger)
		m.stopValkey(instanceID, logger)
		releasePorts()
		_ = os.RemoveAll(configPath)
	}

	// Kubernetes mode: the run's control plane, the instance's namespace and
	// the proxy its kubeconfig points at. Before the configuration, which
	// names the namespace, and before the process, whose start a
	// reachable_after delay is measured from.
	if err := m.startKubernetes(ctx, instanceID, configPath, config, logger); err != nil {
		cleanupSetup()
		return nil, err
	}

	musterOAuthToken, err := m.defaultClientBearer(ctx, instanceID, port, mockOAuthServerInfo)
	if err != nil {
		cleanupSetup()
		return nil, err
	}

	// Postgres: the instance's database on the run's server and the relay
	// its DSN points at, before the process that reads the DSN.
	if err := m.startPostgres(ctx, instanceID, configPath, config, logger); err != nil {
		cleanupSetup()
		return nil, err
	}

	// Generate configuration files (passing mock HTTP server endpoints)
	if err := m.generateConfigFilesWithMocks(configPath, config, port, mockHTTPServerInfo, instanceID, logger); err != nil {
		cleanupSetup()
		return nil, fmt.Errorf("failed to generate config files: %w", err)
	}

	// Kubernetes mode: the rendered definitions become CRs in the instance's
	// namespace, before muster serve lists them at boot.
	if err := m.applyDefinitions(ctx, instanceID, m.definitionsRoot(configPath, instanceID), logger); err != nil {
		cleanupSetup()
		return nil, fmt.Errorf("failed to apply definitions: %w", err)
	}
	// pre_configuration.resources, in order, before muster serve lists them.
	if err := m.applyResources(ctx, instanceID, config, logger); err != nil {
		cleanupSetup()
		return nil, err
	}

	// Start muster serve process with log capture: replica 0 in Kubernetes
	// mode, on the binary upgrade_from names when the scenario upgrades.
	spec := serveSpec{
		configPath:  configPath,
		port:        port,
		metricsPort: metricsPort,
		timing:      instanceTiming{intervals: instanceIntervals(config), clockSocket: clockSocketPath(m.tempDir, port), clockStart: instanceClockStart(config)},
	}
	if m.kubernetesFor(instanceID) != nil {
		spec.replicaID = replicaName(0)
	}
	if spec.binary, err = m.upgradeFromBinary(config); err != nil {
		cleanupSetup()
		return nil, err
	}
	timing := spec.timing
	managedProc, err := m.startMusterProcess(ctx, spec, logger)
	if err != nil {
		cleanupSetup()
		return nil, fmt.Errorf("failed to start muster process: %w", err)
	}

	// Store the managed process
	m.mu.Lock()
	m.processes[instanceID] = managedProc
	m.mu.Unlock()

	// Extract expected resources from configuration
	expectedTools, expectedFamilyMembers := m.extractExpectedToolsWithHTTPMocks(config, mockHTTPServerInfo)
	expectedMCPServers := m.extractExpectedMCPServers(config)

	instance := &MusterInstance{
		ID:                     instanceID,
		ConfigPath:             configPath,
		Port:                   port,
		MetricsPort:            metricsPort,
		Endpoint:               fmt.Sprintf("http://localhost:%d/mcp", port),
		Process:                managedProc.cmd.Process,
		StartTime:              time.Now(),
		Logs:                   nil, // Will be populated when destroying
		ExpectedTools:          expectedTools,
		ExpectedFamilyMembers:  expectedFamilyMembers,
		ExpectedMCPServers:     expectedMCPServers,
		MockHTTPServers:        mockHTTPServerInfo,
		MockOAuthServers:       mockOAuthServerInfo,
		MusterOAuthAccessToken: musterOAuthToken,
	}
	instance.Intervals = timing.intervals
	instance.ClockSocketPath = timing.clockSocket
	instance.ClockStart = timing.clockStart
	instance.ReplicaID = spec.replicaID
	instance.ServeBinaryPath = spec.binary
	if v := m.valkeyFor(instanceID); v != nil {
		instance.ValkeyAddr = v.addr()
	}
	instance.Mode = ModeFilesystem
	if ik := m.kubernetesFor(instanceID); ik != nil {
		instance.Mode = ModeKubernetes
		instance.Namespace = ik.namespace
		instance.KubeconfigPath = ik.kubeconfigPath
		instance.APIServerAddr = ik.proxy.addr()
	}

	if m.debug {
		logger.Debug("🚀 Started muster instance %s on port %d (PID: %d)\n", instanceID, port, managedProc.cmd.Process.Pid)
	}

	// Replica 1 onwards, once replica 0 is ready and leading.
	if err := m.startFurtherReplicas(ctx, instance, config, logger); err != nil {
		_ = m.DestroyInstance(context.WithoutCancel(ctx), instance, logger)
		return nil, fmt.Errorf("failed to start the replicas of %s: %w", instanceID, err)
	}

	return instance, nil
}

// DestroyInstance stops and cleans up an muster serve instance.
// The logger parameter allows scenario-specific logging with prefixes for parallel execution.
func (m *musterInstanceManager) DestroyInstance(ctx context.Context, instance *MusterInstance, logger TestLogger) error {
	// Use provided logger or fall back to manager's logger
	if logger == nil {
		logger = m.logger
	}

	if m.debug {
		logger.Debug("🛑 Destroying muster instance %s (PID: %d)\n", instance.ID, instance.Process.Pid)
	}

	// Replica 1 onwards first, so replica 0 is the last to go.
	furtherLogs := m.stopFurtherReplicas(instance, logger)

	// Get the managed process
	m.mu.RLock()
	managedProc, exists := m.processes[instance.ID]
	m.mu.RUnlock()

	if exists && managedProc != nil {
		// Attempt graceful shutdown first
		if err := m.gracefulShutdown(managedProc, instance.ID, logger); err != nil {
			if m.debug {
				logger.Debug("⚠️  Graceful shutdown failed for %s: %v, forcing termination\n", instance.ID, err)
			}
		}

		// Collect logs before cleanup
		if managedProc.logCapture != nil {
			managedProc.logCapture.close()
			instance.Logs = mergeReplicaLogs(append([]*InstanceLogs{managedProc.logCapture.getLogs()}, furtherLogs...))
		}

		// Clean up from processes map
		m.mu.Lock()
		delete(m.processes, instance.ID)
		m.mu.Unlock()
	}

	// Stop protected MCP servers for this instance
	m.stopProtectedMCPServers(ctx, instance.ID, logger)

	// Stop mock HTTP servers for this instance
	m.stopMockHTTPServers(ctx, instance.ID, logger)

	// Stop mock OAuth servers for this instance
	m.stopMockOAuthServers(ctx, instance.ID, logger)

	// Stop the Valkey stand-in; releases its port
	m.stopValkey(instance.ID, logger)

	// Release the Kubernetes-mode state: proxy and its port, the namespace's CRs
	m.stopKubernetes(instance.ID, logger)

	// Drop the instance's database and role; releases its relay's port
	m.stopPostgres(instance.ID, logger)

	m.mu.Lock()
	delete(m.organizations, instance.ID)
	m.mu.Unlock()

	// Release the reserved ports
	m.releasePort(instance.Port, instance.ID, logger)
	m.releasePort(instance.MetricsPort, instance.ID, logger)

	// Clean up configuration directory unless keepTempConfig is true
	if m.keepTempConfig {
		if m.debug {
			logger.Debug("🔍 Keeping temporary config directory for debugging: %s\n", instance.ConfigPath)
		}
	} else {
		if err := os.RemoveAll(instance.ConfigPath); err != nil {
			if m.debug {
				logger.Debug("⚠️  Failed to remove config directory %s: %v\n", instance.ConfigPath, err)
			}
			return fmt.Errorf("failed to remove config directory: %w", err)
		}
	}

	if m.debug {
		logger.Debug("✅ Destroyed muster instance %s\n", instance.ID)
	}

	return nil
}

// gracefulShutdown attempts to gracefully shutdown an muster process and all its children
func (m *musterInstanceManager) gracefulShutdown(managedProc *managedProcess, instanceID string, logger TestLogger) error {
	if managedProc.cmd == nil || managedProc.cmd.Process == nil {
		return fmt.Errorf("no process to shutdown")
	}

	process := managedProc.cmd.Process

	if m.debug {
		logger.Debug("🛑 Shutting down process group for %s (PID: %d)\n", instanceID, process.Pid)
	}

	// First, send SIGTERM to the entire process group to terminate all children
	if err := m.killProcessGroup(process.Pid, syscall.SIGTERM); err != nil {
		if m.debug {
			logger.Debug("⚠️  Failed to send SIGTERM to process group %d: %v\n", process.Pid, err)
		}
	}

	// Wait for graceful shutdown with timeout. cmd.Wait() is owned by the
	// goroutine started in startMusterProcess; observe termination via the
	// exited channel instead of calling Wait() again.
	shutdownTimeout := 10 * time.Second

	select {
	case <-managedProc.exited:
		if m.debug {
			if err := managedProc.waitErr; err != nil {
				logger.Debug("✅ Process %s exited with: %v\n", instanceID, err)
			} else {
				logger.Debug("✅ Process %s exited gracefully\n", instanceID)
			}
		}
		// Ensure any remaining child processes are killed
		_ = m.killProcessGroup(process.Pid, syscall.SIGKILL)
		return nil
	case <-time.After(shutdownTimeout):
		if m.debug {
			logger.Debug("⏰ Graceful shutdown timeout for %s, forcing kill of entire process group\n", instanceID)
		}
		// Force kill the entire process group
		return m.killProcessGroup(process.Pid, syscall.SIGKILL)
	}
}

// WaitForReady waits for an instance to be ready to accept connections and has all expected resources available.
// The logger parameter allows scenario-specific logging with prefixes for parallel execution.
func (m *musterInstanceManager) WaitForReady(ctx context.Context, instance *MusterInstance, logger TestLogger) error {
	// Use provided logger or fall back to manager's logger
	if logger == nil {
		logger = m.logger
	}

	if m.debug {
		logger.Debug("⏳ Waiting for muster instance %s to be ready at %s\n", instance.ID, instance.Endpoint)
	}

	timeout := 60 * time.Second // Increased timeout for more complex setups
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
	}

	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	// Look up the managed process so we can detect an early exit (e.g. a failed
	// port bind) instead of polling a dead port until the deadline. A nil
	// channel blocks forever, so the select degrades gracefully if absent.
	m.mu.RLock()
	managedProc := m.processes[instance.ID]
	m.mu.RUnlock()
	var procExited <-chan struct{}
	if managedProc != nil {
		procExited = managedProc.exited
	}

	// First wait for port to be available
	portReady := false
	for !portReady {
		select {
		case <-readyCtx.Done():
			if m.debug {
				m.showLogs(instance, logger)
			}
			return fmt.Errorf("timeout waiting for muster instance port to be ready")
		case <-procExited:
			// The process died before its port came up — surface this
			// immediately (with captured output) rather than waiting out the
			// full deadline, which also frees the worker slot and avoids
			// starving other parallel scenarios.
			return m.processExitedError(instance, managedProc, logger)
		case <-ticker.C:
			// Check if port is accepting connections
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", instance.Port), 1*time.Second)
			if err == nil {
				_ = conn.Close()
				portReady = true
				if m.debug {
					logger.Debug("✅ Port %d is ready\n", instance.Port)
				}
			} else if m.debug {
				logger.Debug("🔍 Port %d not ready yet: %v\n", instance.Port, err)
			}
		}
	}

	// Now wait for services to be fully initialized
	if m.debug {
		logger.Debug("⏳ Waiting for services to be fully initialized and all resources to be available...\n")
	}

	// Create MCP client to check availability
	mcpClient := NewMCPTestClient(m.debug)
	defer func() { _ = mcpClient.Close() }()

	// Connect to the MCP aggregator
	// Use authenticated connection if muster's OAuth server is enabled
	connectCtx, connectCancel := context.WithTimeout(readyCtx, 5*time.Second)
	defer connectCancel()

	// Retry connection until successful or timeout
	var connected bool
	for !connected {
		select {
		case <-connectCtx.Done():
			if m.debug {
				logger.Debug("⚠️  Failed to connect to MCP aggregator, proceeding anyway\n")
			}
			// If we can't connect to MCP, fall back to the old behavior
			time.Sleep(3 * time.Second)
			return nil
		case <-procExited:
			// The process crashed after binding its port but before the
			// aggregator was reachable — fail fast instead of retrying until
			// the connect deadline.
			return m.processExitedError(instance, managedProc, logger)
		case <-time.After(100 * time.Millisecond):
			var err error
			if instance.MusterOAuthAccessToken != "" {
				err = mcpClient.ConnectWithAuth(connectCtx, instance.Endpoint, instance.MusterOAuthAccessToken)
			} else {
				err = mcpClient.Connect(connectCtx, instance.Endpoint)
			}
			if err == nil {
				connected = true
				if m.debug {
					logger.Debug("✅ Connected to MCP aggregator\n")
				}
			} else if m.debug {
				logger.Debug("🔍 Waiting for MCP connection: %v\n", err)
			}
		}
	}

	// Extract expected resources from the pre-configuration
	expectedTools := m.extractExpectedToolsFromInstance(instance)
	expectedWorkflows := m.extractExpectedWorkflowsFromInstance(instance)
	expectedMCPServers := m.extractExpectedMCPServersFromInstance(instance)

	if len(expectedTools) == 0 && len(expectedWorkflows) == 0 && len(expectedMCPServers) == 0 {
		if m.debug {
			logger.Debug("ℹ️  No expected resources specified, waiting for basic service readiness\n")
		}
		return nil
	}

	if m.debug {
		if len(expectedTools) > 0 {
			logger.Debug("🎯 Waiting for %d expected tools: %v\n", len(expectedTools), expectedTools)
		}
		if len(instance.ExpectedFamilyMembers) > 0 {
			logger.Debug("🎯 Waiting for every member of the family tools: %v\n", instance.ExpectedFamilyMembers)
		}
		if len(expectedWorkflows) > 0 {
			logger.Debug("🎯 Waiting for %d expected Workflows: %v\n", len(expectedWorkflows), expectedWorkflows)
		}
		if len(expectedMCPServers) > 0 {
			logger.Debug("🎯 Waiting for %d expected MCP servers: %v\n", len(expectedMCPServers), expectedMCPServers)
		}
	}

	// Wait for all expected resources to be available. The deadline is
	// configurable (--readiness-timeout) because it scales with machine load:
	// at high --parallel on a contended CI container, healthy instances can
	// need longer than the local default (giantswarm/muster#1101).
	resourceTimeout := m.readinessTimeout
	resourceCtx, resourceCancel := context.WithTimeout(readyCtx, resourceTimeout)
	defer resourceCancel()

	resourceTicker := time.NewTicker(100 * time.Millisecond)
	defer resourceTicker.Stop()

	// Retained across ticks so the timeout error can say what was still
	// missing. Without it the failure reads only "timeout waiting for all
	// expected resources", which names neither the server nor the tool and
	// makes every occurrence a log dig.
	var lastNotReadyReasons []string

	// Transition history: one entry each time the not-ready reason CHANGES,
	// stamped with the elapsed wait. The final tick's reason alone cannot
	// distinguish "the tool never registered for 15s" from "the aggregator
	// answered fine for 14s and only the last poll timed out" — the history
	// can (giantswarm/muster#1101).
	type reasonTransition struct {
		at      time.Duration
		reasons string
	}
	var reasonHistory []reasonTransition
	const maxReasonTransitions = 8
	resourceWaitStart := time.Now()

	for {
		select {
		case <-resourceCtx.Done():
			if m.debug {
				logger.Debug("⚠️  Resource availability check timed out, checking what's available...\n")
				// Show what's available for debugging
				if len(expectedTools) > 0 {
					if availableTools, err := m.listToolsViaMeta(mcpClient, context.Background()); err == nil {
						logger.Debug("🛠️  Available tools: %v\n", availableTools)
						logger.Debug("🎯 Expected tools: %v\n", expectedTools)
					}
				}
				if len(expectedMCPServers) > 0 {
					if serverStates, err := m.checkMCPServersAvailability(mcpClient, context.Background()); err == nil {
						logger.Debug("🔌 Registered MCP server states: %v\n", serverStates)
						logger.Debug("🎯 Expected MCP servers: %v\n", expectedMCPServers)
					}
				}
			}
			if len(lastNotReadyReasons) > 0 {
				history := make([]string, len(reasonHistory))
				for i, tr := range reasonHistory {
					history[i] = fmt.Sprintf("[%.1fs] %s", tr.at.Seconds(), tr.reasons)
				}
				return fmt.Errorf("timeout waiting for all expected resources to be available after %s: %s (reason history: %s)",
					resourceTimeout, strings.Join(lastNotReadyReasons, "; "), strings.Join(history, " | "))
			}
			return fmt.Errorf("timeout waiting for all expected resources to be available after %s", resourceTimeout)
		case <-procExited:
			// The process died while we were waiting for its resources to
			// register — surface the crash immediately rather than polling a
			// dead aggregator until the resource deadline.
			return m.processExitedError(instance, managedProc, logger)
		case <-resourceTicker.C:
			allReady := true
			var notReadyReasons []string

			// Check tools availability via the list_tools meta-tool.
			// MCP tools/list only returns meta-tools; downstream tools are
			// discovered through the list_tools meta-tool.
			if len(expectedTools) > 0 {
				availableTools, err := m.listToolsViaMeta(mcpClient, resourceCtx)
				if err != nil {
					if m.debug {
						logger.Debug("🔍 Failed to list tools: %v\n", err)
					}
					allReady = false
					// Carry the error: "tools check failed" alone cannot
					// distinguish an aggregator that is still starting from one
					// that is answering but short a tool.
					notReadyReasons = append(notReadyReasons, fmt.Sprintf("tools check failed: %v", err))
				} else {
					missingTools := m.findMissingTools(expectedTools, availableTools)
					if len(missingTools) > 0 {
						allReady = false
						notReadyReasons = append(notReadyReasons, fmt.Sprintf("missing tools: %v", missingTools))
					} else if len(instance.ExpectedFamilyMembers) > 0 {
						// A family tool is listed once its first member
						// registers; wait for every member it is expected on.
						missingMembers, err := findMissingFamilyMembers(resourceCtx, mcpClient, instance.ExpectedFamilyMembers)
						if err != nil {
							allReady = false
							notReadyReasons = append(notReadyReasons, fmt.Sprintf("family members check failed: %v", err))
						} else if len(missingMembers) > 0 {
							allReady = false
							notReadyReasons = append(notReadyReasons, fmt.Sprintf("missing family members: %v", missingMembers))
						}
					}
				}
			}

			// Check Workflow availability (if any expected)
			if len(expectedWorkflows) > 0 {
				availableWorkflows, err := m.checkWorkflowsAvailability(mcpClient, resourceCtx)
				if err != nil {
					if m.debug {
						logger.Debug("🔍 Failed to list workflows: %v\n", err)
					}
					allReady = false
					notReadyReasons = append(notReadyReasons, fmt.Sprintf("workflows check failed: %v", err))
				} else {
					for _, workflowName := range expectedWorkflows {
						found := false
						for _, available := range availableWorkflows {
							if available == workflowName {
								found = true
								break
							}
						}
						if !found {
							allReady = false
							notReadyReasons = append(notReadyReasons, fmt.Sprintf("Workflow %s not available", workflowName))
						}
					}
				}
			}

			// Check MCP server availability (if any expected)
			// This is critical for OAuth-protected servers which must be registered
			// before tests can call core_auth_login
			if len(expectedMCPServers) > 0 {
				serverStates, err := m.checkMCPServersAvailability(mcpClient, resourceCtx)
				if err != nil {
					if m.debug {
						logger.Debug("🔍 Failed to list MCP servers: %v\n", err)
					}
					allReady = false
					notReadyReasons = append(notReadyReasons, fmt.Sprintf("MCP servers check failed: %v", err))
				} else {
					missingServers := m.findMissingMCPServers(expectedMCPServers, serverStates)
					if len(missingServers) > 0 {
						allReady = false
						notReadyReasons = append(notReadyReasons, fmt.Sprintf("missing MCP servers: %v", missingServers))
					}
				}
			}

			lastNotReadyReasons = notReadyReasons

			if joined := strings.Join(notReadyReasons, "; "); joined != "" &&
				(len(reasonHistory) == 0 || reasonHistory[len(reasonHistory)-1].reasons != joined) {
				if len(reasonHistory) < maxReasonTransitions {
					reasonHistory = append(reasonHistory, reasonTransition{at: time.Since(resourceWaitStart), reasons: joined})
				} else {
					// Keep the first transitions and always the latest one.
					reasonHistory[maxReasonTransitions-1] = reasonTransition{at: time.Since(resourceWaitStart), reasons: joined}
				}
			}

			if allReady {
				if m.debug {
					logger.Debug("✅ All expected resources are available!\n")
				}

				return nil
			}

			if m.debug {
				logger.Debug("⏳ Still waiting for resources: %v\n", notReadyReasons)
			}
		}
	}
}

// extractExpectedToolsFromInstance gets the expected tools stored in the instance
func (m *musterInstanceManager) extractExpectedToolsFromInstance(instance *MusterInstance) []string {
	return instance.ExpectedTools
}

// listToolsViaMeta pages through the list_tools meta-tool to discover all
// available downstream tools. MCP tools/list only returns meta-tools, so this
// is the correct way to check downstream tool availability.
func (m *musterInstanceManager) listToolsViaMeta(client MCPTestClient, ctx context.Context) ([]string, error) {
	return listToolNames(ctx, client)
}

// findMissingTools returns tools that are expected but not found in available tools
func (m *musterInstanceManager) findMissingTools(expectedTools, availableTools []string) []string {
	var missing []string

	for _, expected := range expectedTools {
		found := false
		for _, available := range availableTools {
			// Check for exact match
			if available == expected {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, expected)
		}
	}

	return missing
}

// showLogs displays the recent logs from an muster instance
func (m *musterInstanceManager) showLogs(instance *MusterInstance, logger TestLogger) {
	logDir := filepath.Join(instance.ConfigPath, "logs")

	// Show stdout logs
	stdoutPath := filepath.Join(logDir, "stdout.log")
	if content, err := os.ReadFile(stdoutPath); err == nil && len(content) > 0 { //nolint:gosec
		logger.Debug("📄 Instance %s stdout logs:\n%s\n", instance.ID, string(content))
	}

	// Show stderr logs
	stderrPath := filepath.Join(logDir, "stderr.log")
	if content, err := os.ReadFile(stderrPath); err == nil && len(content) > 0 { //nolint:gosec
		logger.Debug("🚨 Instance %s stderr logs:\n%s\n", instance.ID, string(content))
	}
}

// capturedLogTail returns a short, human-readable tail of the process's captured
// stderr (falling back to stdout) for embedding in error messages. Returns an
// empty string when no output was captured. The tail is bounded so error
// messages stay readable.
func capturedLogTail(mp *managedProcess) string {
	if mp == nil || mp.logCapture == nil {
		return ""
	}
	logs := mp.logCapture.getLogs()
	out := logs.Stderr
	if strings.TrimSpace(out) == "" {
		out = logs.Stdout
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return ""
	}
	const maxTail = 1000
	if len(out) > maxTail {
		out = "..." + out[len(out)-maxTail:]
	}
	return "\n--- captured muster output ---\n" + out
}

// InstanceExitStatus reports whether the instance's muster serve process has
// already exited, and with what result. Reading waitErr is safe only after
// observing the closed exited channel.
func (m *musterInstanceManager) InstanceExitStatus(instance *MusterInstance) (bool, error) {
	m.mu.RLock()
	managedProc := m.processes[instance.ID]
	m.mu.RUnlock()
	if managedProc == nil {
		return false, nil
	}
	select {
	case <-managedProc.exited:
		return true, managedProc.waitErr
	default:
		return false, nil
	}
}

// processExitedError builds the standard error returned from WaitForReady when
// the muster serve process terminates before the instance becomes ready. It
// surfaces the wait result and a bounded tail of the captured output, and shows
// the full logs in debug mode. Reading managedProc.waitErr here is safe because
// callers reach this path only after observing the closed exited channel.
func (m *musterInstanceManager) processExitedError(instance *MusterInstance, managedProc *managedProcess, logger TestLogger) error {
	if m.debug {
		m.showLogs(instance, logger)
	}
	detail := capturedLogTail(managedProc) + portCollisionDiagnostics(instance, managedProc)
	if managedProc.waitErr == nil {
		// cmd.Wait returned nil: the process exited with code 0 before the
		// instance became ready. %w on a nil error would render "%!w(<nil>)".
		return fmt.Errorf("muster instance process exited (code 0) before becoming ready%s", detail)
	}
	return fmt.Errorf("muster instance process exited before becoming ready: %w%s",
		managedProc.waitErr, detail)
}

// portCollisionDiagnostics names the sockets holding the instance's ports when
// its process died of "address already in use" — the one startup failure whose
// cause has left the process by the time the harness reads the error. Taken
// the moment the exit is observed, the table usually still shows the occupant
// (a foreign listener, a lingering client socket, another instance), which a
// bare EADDRINUSE never does. Empty when the failure is something else or the
// platform has no /proc.
func portCollisionDiagnostics(instance *MusterInstance, mp *managedProcess) string {
	if mp == nil || mp.logCapture == nil {
		return ""
	}
	logs := mp.logCapture.getLogs()
	if !strings.Contains(logs.Stderr+logs.Stdout, "address already in use") {
		return ""
	}
	occupants := netdiag.PortOccupants(instance.Port, instance.MetricsPort)
	if occupants == "" {
		occupants = "(no socket on these ports is visible any more)\n"
	}
	return fmt.Sprintf("\n--- sockets on the instance's ports %d and %d at failure ---\n%s",
		instance.Port, instance.MetricsPort, strings.TrimRight(occupants, "\n"))
}

// findAvailablePort finds an available port starting from the base port with atomic reservation
func (m *musterInstanceManager) findAvailablePort(instanceID string, logger TestLogger) (int, error) {
	m.portMu.Lock()
	defer m.portMu.Unlock()

	// First pass: prefer ports outside the OS ephemeral range. Such ports can
	// never be handed to a mock server's net.Listen(":0"), so muster serve is
	// guaranteed to bind the reserved port even though the probe listener is
	// briefly closed before exec (see reservedListeners / startMusterProcess).
	if port, ok := m.reservePortLocked(instanceID, logger, true); ok {
		return port, nil
	}

	// Fallback: the whole configured window lies inside the ephemeral range, so
	// no safe port is available. Allocate inside it anyway to preserve behavior.
	// Without guard listeners this is a real exposure — ephemeral collisions
	// cause rare setup flakes — so warn; with guards the overlap is harmless.
	if !m.portGuards {
		logger.Info("⚠️  base port window [%d, %d] falls inside the OS ephemeral range [%d, %d]; "+
			"instance ports may rarely be stolen by mock servers. Use a base port below %d to avoid this.\n",
			m.basePort, m.basePort+portWindowSize-1, m.ephemeralLow, m.ephemeralHigh, m.ephemeralLow)
	}
	if port, ok := m.reservePortLocked(instanceID, logger, false); ok {
		return port, nil
	}

	return 0, m.portWindowExhaustedError()
}

// portWindowSize is the number of ports, starting at the base port, the
// allocator scans. --parallel 50 needs exactly 100 (MCP + metrics port per
// instance). Allocation always takes the lowest free port so the harness's
// footprint stays compact: every port an instance has used carries its
// TIME_WAIT sockets for a minute afterwards, and when the window overlaps the
// OS ephemeral range each such port is one fewer for everyone else's
// net.Listen(":0").
const portWindowSize = 100

// portGuardHost is the loopback address guard listeners bind. Any address in
// 127.0.0.0/8 other than 127.0.0.1 works on Linux without configuration; the
// point is that it differs from the address muster serve binds so the two
// listeners never conflict.
const portGuardHost = "127.0.0.2"

// portGuardsSupported reports whether the harness can hold guard listeners on
// portGuardHost. Only Linux bind-conflict semantics are known to give a
// specific-address listener the properties reservedGuards relies on (blocks
// wildcard binds and the ephemeral port search, coexists with a listener on a
// different specific address); macOS also lacks the 127.0.0.2 alias. Other
// platforms keep the probe-only strategy.
func portGuardsSupported() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(portGuardHost, "0"))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// PortAllocationBanner describes the port-allocation environment for the run
// banner: the port window, the OS ephemeral range (its overlap with the window
// is the precondition for stolen-port flakes) and whether guard listeners are
// active. One line per run so a CI log carries what "address already in use"
// diagnostics need.
func PortAllocationBanner(basePort int) string {
	low, high := detectEphemeralPortRange()
	guards := "off"
	if portGuardsSupported() {
		guards = "on"
	}
	return fmt.Sprintf("port window: [%d, %d], ephemeral range: [%d, %d], port guards: %s",
		basePort, basePort+portWindowSize-1, low, high, guards)
}

// probeAddr is the address the availability probe listens on. With guards the
// probe must bind the exact address muster serve will use (a wildcard probe
// would collide with the harness's own guard); without guards the wildcard
// probe also reserves the port against wildcard binds, see probePort.
func (m *musterInstanceManager) probeAddr(port int) string {
	if m.portGuards {
		return fmt.Sprintf("127.0.0.1:%d", port)
	}
	return fmt.Sprintf(":%d", port)
}

// probePort binds probeAddr and returns the listener, or an error if the port
// is taken. A wildcard probe is not enough by itself: macOS lets it succeed
// beside another process's listener on 127.0.0.1:<port>, which then receives
// the connections to that address. It is tried first and freed again, as other
// systems refuse the wildcard bind while it is held.
func (m *musterInstanceManager) probePort(port int) (net.Listener, error) {
	if !m.portGuards {
		loopback, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			return nil, err
		}
		if err := loopback.Close(); err != nil {
			return nil, err
		}
	}
	return net.Listen("tcp", m.probeAddr(port))
}

// reservePortLocked scans the port window from the base port and reserves the
// lowest available port, returning it. When skipEphemeral is true, ports that
// fall inside the OS ephemeral range are skipped. Caller must hold portMu.
func (m *musterInstanceManager) reservePortLocked(instanceID string, logger TestLogger, skipEphemeral bool) (int, bool) {
	for i := 0; i < portWindowSize; i++ {
		port := m.basePort + i

		// Check if already reserved by another instance
		if existingInstanceID, reserved := m.reservedPorts[port]; reserved {
			if m.debug {
				logger.Debug("🔒 Port %d already reserved by instance %s, skipping\n", port, existingInstanceID)
			}
			continue
		}

		// Skip ephemeral-range ports on the preferred pass.
		if skipEphemeral && m.isEphemeralPort(port) {
			if m.debug {
				logger.Debug("🚫 Port %d is in the OS ephemeral range [%d, %d], skipping\n", port, m.ephemeralLow, m.ephemeralHigh)
			}
			continue
		}

		// Guard first: it fails while a wildcard listener or another harness's
		// guard owns the port, which covers one of the two ways the port can
		// be taken.
		var guard net.Listener
		if m.portGuards {
			g, err := net.Listen("tcp", net.JoinHostPort(portGuardHost, strconv.Itoa(port)))
			if err != nil {
				if m.debug {
					logger.Debug("🔍 Port %d not available (guard bind failed): %v\n", port, err)
				}
				continue
			}
			guard = g
		}

		// Then probe the address muster serve will bind (see probeAddr); this
		// catches occupants the guard cannot see, such as a listener or a
		// lingering client socket on 127.0.0.1:<port>.
		ln, err := m.probePort(port)
		if err != nil {
			if guard != nil {
				_ = guard.Close()
			}
			if m.debug {
				logger.Debug("🔍 Port %d not available (in use): %v\n", port, err)
			}
			continue // Port not available, try next
		}

		// Keep the probe listener open (do NOT close here). Closing it now would
		// free the port at the OS level; startMusterProcess closes it right
		// before exec. The guard stays bound until releasePort and covers the
		// exec window the probe cannot.
		m.reservedPorts[port] = instanceID
		m.reservedListeners[port] = ln
		if guard != nil {
			m.reservedGuards[port] = guard
		}

		if m.debug {
			logger.Debug("✅ Reserved port %d for instance %s\n", port, instanceID)
		}

		return port, true
	}

	return 0, false
}

// isEphemeralPort reports whether port lies within the OS ephemeral port range.
func (m *musterInstanceManager) isEphemeralPort(port int) bool {
	return port >= m.ephemeralLow && port <= m.ephemeralHigh
}

// detectEphemeralPortRange returns the OS ephemeral (local) port range. On Linux
// it reads /proc/sys/net/ipv4/ip_local_port_range; on other platforms, or if the
// value cannot be read, it falls back to the common 32768-60999 range. The
// range is used to keep test instance ports away from ports the OS may hand out
// to net.Listen(":0") callers (see musterInstanceManager.ephemeralLow).
func detectEphemeralPortRange() (int, int) {
	const fallbackLow, fallbackHigh = 32768, 60999

	data, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return fallbackLow, fallbackHigh
	}

	fields := strings.Fields(string(data))
	if len(fields) != 2 {
		return fallbackLow, fallbackHigh
	}

	low, errLow := strconv.Atoi(fields[0])
	high, errHigh := strconv.Atoi(fields[1])
	if errLow != nil || errHigh != nil || low <= 0 || high < low {
		return fallbackLow, fallbackHigh
	}

	return low, high
}

// closeReservedListener closes and forgets the probe listener held open for the
// given port. It is called immediately before muster serve binds the port so the
// child process can take it over. Safe to call multiple times.
func (m *musterInstanceManager) closeReservedListener(port int) {
	m.portMu.Lock()
	defer m.portMu.Unlock()
	m.releaseReservedListenerLocked(port)
}

// takeReservedListener hands the probe listener held open for the given port
// over to the caller, who owns it from then on; nil when none is held. The
// harness takes over a listener it serves itself instead of closing it and
// binding the port again (see instanceValkey.reserved).
func (m *musterInstanceManager) takeReservedListener(port int) net.Listener {
	m.portMu.Lock()
	defer m.portMu.Unlock()
	ln := m.reservedListeners[port]
	delete(m.reservedListeners, port)
	return ln
}

// releaseReservedListenerLocked closes and removes the held probe listener for
// the given port. Caller must hold portMu.
func (m *musterInstanceManager) releaseReservedListenerLocked(port int) {
	if ln, ok := m.reservedListeners[port]; ok {
		_ = ln.Close()
		delete(m.reservedListeners, port)
	}
}

// releaseReservedGuardLocked closes and removes the guard listener for the
// given port, making it available to the OS again. Caller must hold portMu.
func (m *musterInstanceManager) releaseReservedGuardLocked(port int) {
	if g, ok := m.reservedGuards[port]; ok {
		_ = g.Close()
		delete(m.reservedGuards, port)
	}
}

// releasePort releases a reserved port back to the available pool
func (m *musterInstanceManager) releasePort(port int, instanceID string, logger TestLogger) {
	m.portMu.Lock()
	defer m.portMu.Unlock()

	// Check if the port is actually reserved by this instance
	if existingInstanceID, reserved := m.reservedPorts[port]; reserved {
		if existingInstanceID != instanceID {
			if m.debug {
				logger.Debug("⚠️  Port %d was reserved by different instance %s, not releasing\n", port, existingInstanceID)
			}
			return
		}
		delete(m.reservedPorts, port)
		if m.debug {
			logger.Debug("🔓 Released port %d from instance %s\n", port, instanceID)
		}
	} else if m.debug {
		logger.Debug("ℹ️  Port %d was not reserved, nothing to release\n", port)
	}

	// Close any probe listener still held for this port (e.g. when setup failed
	// before muster serve was started) and the guard that protected the port
	// for the instance's lifetime. Both idempotent if already closed.
	m.releaseReservedListenerLocked(port)
	m.releaseReservedGuardLocked(port)
}

// startMusterProcess starts an muster serve process.
//
// port and metricsPort are the instance's reserved ports. Where listenfds is
// supported, muster serve inherits the probe listeners held open for them (see
// findAvailablePort) and binds neither port itself; elsewhere the probes are
// closed immediately before exec and muster serve binds the ports.
func (m *musterInstanceManager) startMusterProcess(ctx context.Context, spec serveSpec, logger TestLogger) (*managedProcess, error) {
	configPath, port, metricsPort, timing := spec.configPath, spec.port, spec.metricsPort, spec.timing
	// The binary under test, unless the spec names another (upgrade_from).
	musterPath := spec.binary
	if musterPath == "" {
		var err error
		if musterPath, err = m.getMusterBinaryPath(); err != nil {
			return nil, fmt.Errorf("failed to find muster binary: %w", err)
		}
	}

	// muster serve should use the muster subdirectory as config path
	musterConfigPath := filepath.Join(configPath, "muster")

	// Create command
	args := []string{
		"serve",
		"--config-path", musterConfigPath,
		"--debug",
	}

	// If the test harness collected mock OAuth CA certs into a combined bundle
	// (see configureOAuthForInstance / collectAndWriteCACertificates), pass it
	// via --extra-ca-file so muster's process-wide http.DefaultTransport trusts
	// the self-signed test certs for OAuth proxy, token exchange, and Dex
	// provider calls.
	combinedCAFile := filepath.Join(musterConfigPath, "mock-oauth-ca.pem")
	if _, err := os.Stat(combinedCAFile); err == nil {
		args = append(args, "--extra-ca-file", combinedCAFile)
	}

	cmd := exec.CommandContext(ctx, musterPath, args...) //nolint:gosec

	// The OTEL_* trio turns on the self-hosted Prometheus exporter on
	// metricsPort. It is enabled for every instance rather than per scenario:
	// muster resolves the exporter once at startup from the environment, and an
	// unscraped exporter costs one idle listener. This is what makes exported
	// metrics assertable end to end, through the real OTel pipeline, rather
	// than only in Go unit tests.
	// GOMAXPROCS=2: a test instance is a small, mostly-idle server, and on
	// CircleCI's docker executor (CPU allocated via cgroup shares, no quota)
	// the Go runtime cannot right-size itself — every instance would size for
	// the HOST's cores (30+) while the job gets ~4 vCPUs of shares. Fifty such
	// oversized runtimes thrash the scheduler; under a starved CPU this alone
	// crashes instances mid-boot (giantswarm/muster#1101). Deterministically
	// lean children remove the dependence on the container's broken CPU count.
	// MUSTER_TEST_INSTANCE_GOMAXPROCS overrides for experiments.
	childGOMAXPROCS := os.Getenv("MUSTER_TEST_INSTANCE_GOMAXPROCS")
	if childGOMAXPROCS == "" {
		childGOMAXPROCS = "2"
	}
	env := slices.DeleteFunc(os.Environ(), func(e string) bool {
		return strings.HasPrefix(e, "GOMAXPROCS=") || isHarnessPostgresEnv(e)
	})
	cmd.Env = append(env, "GOMAXPROCS="+childGOMAXPROCS)
	// A crash or a SIGQUIT (dumpGoroutines) prints every goroutine, not only
	// the one that panicked or was signalled: the others are where a request
	// that never returned is stuck.
	cmd.Env = append(cmd.Env, "GOTRACEBACK=all")
	// The lifecycle timers' schedule and the controllable clock, see timingEnv.
	cmd.Env = append(cmd.Env, timingEnv(timing)...)
	// With inherited listeners the exporter serves the one named metrics;
	// the host and port stay for the platforms without.
	metricsExporter := "prometheus"
	if listenfds.Supported {
		metricsExporter = listenfds.PrometheusExporter
	}
	cmd.Env = append(cmd.Env,
		"OTEL_METRICS_EXPORTER="+metricsExporter,
		"OTEL_EXPORTER_PROMETHEUS_HOST=127.0.0.1",
		fmt.Sprintf("OTEL_EXPORTER_PROMETHEUS_PORT=%d", metricsPort),
	)

	// A Kubernetes-mode instance reads its API server from the kubeconfig the
	// harness wrote next to its configuration (startKubernetes), a further
	// replica from its own (newReplicaRelay); muster's config detection
	// honours KUBECONFIG.
	kubeconfig := spec.kubeconfig
	if kubeconfig == "" {
		kubeconfig = filepath.Join(configPath, "kubeconfig")
	}
	if fileExists(kubeconfig) {
		cmd.Env = append(cmd.Env, "KUBECONFIG="+kubeconfig)
	}
	// Its identity as a replica.
	cmd.Env = append(cmd.Env, replicaEnv(spec.replicaID)...)
	// Likewise the DSNs of the instance's database (startPostgres); the
	// harness's own environment never names one (isHarnessPostgresEnv).
	cmd.Env = append(cmd.Env, postgresEnv(configPath)...)
	// The proxy of organizations' destinations (applyOrganizationEgress).
	cmd.Env = append(cmd.Env, organizationEgressEnv(musterConfigPath)...)

	// Configure the process attributes (platform-specific)
	configureProcAttr(cmd)

	if m.debug {
		logger.Debug("🚀 Starting command: %s %v\n", musterPath, args)
	}

	// Create log capture
	logCapture := newLogCapture()

	// Set up stdout/stderr capture
	cmd.Stdout = logCapture.stdoutWriter
	cmd.Stderr = logCapture.stderrWriter

	// Hand the ports down as inherited listeners: a probe closed here and
	// bound again by muster serve fails with "address already in use" when
	// another child forked in between still holds it. Where descriptors cannot
	// be passed, release the probes just before exec; the guard listeners
	// (reservedGuards) keep ephemeral allocations off the ports meanwhile.
	var inherited []*os.File
	if listenfds.Supported {
		files, err := m.passListeners(cmd, port, metricsPort)
		if err != nil {
			logCapture.close()
			return nil, err
		}
		inherited = files
	} else {
		m.closeReservedListener(port)
		m.closeReservedListener(metricsPort)
	}

	// Start the process; it holds the inherited sockets from here on.
	err := cmd.Start()
	for _, f := range inherited {
		_ = f.Close()
	}
	if err != nil {
		logCapture.close()
		return nil, fmt.Errorf("failed to start muster process: %w", err)
	}

	managedProc := &managedProcess{
		cmd:        cmd,
		logCapture: logCapture,
		exited:     make(chan struct{}),
		replicaID:  spec.replicaID,
	}

	// A single goroutine owns cmd.Wait() so termination can be observed via the
	// exited channel from multiple places without calling Wait() twice.
	go func() {
		managedProc.waitErr = cmd.Wait()
		close(managedProc.exited)
	}()

	return managedProc, nil
}

// passListeners makes cmd inherit the listeners muster serve serves its API
// and its Prometheus exporter on, and returns the descriptors to close once
// cmd started. The first start takes the probe listeners over; a restart
// binds the ports again, its predecessor having exited.
func (m *musterInstanceManager) passListeners(cmd *exec.Cmd, port, metricsPort int) ([]*os.File, error) {
	api, err := m.serveListener(port)
	if err != nil {
		return nil, err
	}
	defer func() { _ = api.Close() }()
	metrics, err := m.serveListener(metricsPort)
	if err != nil {
		return nil, err
	}
	defer func() { _ = metrics.Close() }()
	return listenfds.Pass(cmd,
		listenfds.Listener{Name: listenfds.API, Listener: api},
		listenfds.Listener{Name: listenfds.Metrics, Listener: metrics},
	)
}

// serveListener returns a listener on the reserved port: the probe held open
// since the reservation, or a new one on the address the probe bound.
func (m *musterInstanceManager) serveListener(port int) (net.Listener, error) {
	if ln := m.takeReservedListener(port); ln != nil {
		return ln, nil
	}
	ln, err := net.Listen("tcp", m.probeAddr(port))
	if err != nil {
		return nil, fmt.Errorf("failed to bind port %d for muster serve: %w", port, err)
	}
	return ln, nil
}

// fileExists reports whether path names an existing regular file.
func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// writeYAMLFile writes data to a YAML file
func (m *musterInstanceManager) writeYAMLFile(filename string, data interface{}, logger TestLogger) error {
	yamlData, err := yaml.Marshal(data)
	if err != nil {
		return fmt.Errorf("failed to marshal YAML: %w", err)
	}

	if err := os.WriteFile(filename, yamlData, 0644); err != nil { //nolint:gosec
		return fmt.Errorf("failed to write file: %w", err)
	}

	if m.debug {
		logger.Debug("📝 Generated config file: %s\n", filename)
		logger.Debug("📄 Content:\n%s\n", string(yamlData))
	}

	return nil
}

// sanitizeFileName sanitizes a string to be safe for use as a filename
func sanitizeFileName(name string) string {
	// Replace invalid characters with underscores
	replacer := strings.NewReplacer(
		"/", "_",
		"\\", "_",
		":", "_",
		"*", "_",
		"?", "_",
		"\"", "_",
		"<", "_",
		">", "_",
		"|", "_",
		" ", "_",
	)

	sanitized := replacer.Replace(name)

	// Limit length
	if len(sanitized) > 50 {
		sanitized = sanitized[:50]
	}

	return sanitized
}

// GetMockHTTPServer returns a mock HTTP server for the given instance and server name.
func (m *musterInstanceManager) GetMockHTTPServer(instanceID, serverName string) *mock.HTTPServer {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if servers, ok := m.mockHTTPServers[instanceID]; ok {
		return servers[serverName]
	}
	return nil
}

// GetProtectedMCPServer returns a protected MCP server for the given instance and server name.
func (m *musterInstanceManager) GetProtectedMCPServer(instanceID, serverName string) *mock.ProtectedMCPServer {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if servers, ok := m.protectedMCPServers[instanceID]; ok {
		return servers[serverName]
	}
	return nil
}

// stopMockHTTPServers stops all mock HTTP servers for a given instance
func (m *musterInstanceManager) stopMockHTTPServers(ctx context.Context, instanceID string, logger TestLogger) {
	// Use provided logger or fall back to manager's logger
	if logger == nil {
		logger = m.logger
	}

	m.mu.Lock()
	servers, exists := m.mockHTTPServers[instanceID]
	if exists {
		delete(m.mockHTTPServers, instanceID)
	}
	// The clock the mocks recorded on goes with them.
	delete(m.scenarioClocks, instanceID)
	m.mu.Unlock()

	if !exists || len(servers) == 0 {
		return
	}

	for name, server := range servers {
		if m.debug {
			logger.Debug("🛑 Stopping mock HTTP server %s\n", name)
		}

		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := server.Stop(stopCtx); err != nil {
			if m.debug {
				logger.Debug("⚠️  Failed to stop mock HTTP server %s: %v\n", name, err)
			}
		}
		cancel()
	}
}

// configureOAuthForInstance configures OAuth proxy and server settings for a test instance.
// This is extracted from generateConfigFilesWithMocks for readability.
// Uses the consolidated OAuth config structure: oauth.mcpClient + oauth.server
// A muster_broker or provider_apps section it cannot render fails the
// scenario's setup instead of starting muster without it.
func (m *musterInstanceManager) configureOAuthForInstance(
	aggregatorConfig map[string]interface{},
	config *MusterPreConfiguration,
	port int,
	instanceID string,
	musterConfigPath string,
	logger TestLogger,
) error {
	// Build OAuth MCP client/proxy config - this allows muster to handle OAuth flows for protected MCP servers
	oauthMCPClientConfig := map[string]interface{}{
		keyEnabled:     true,
		"publicUrl":    fmt.Sprintf("http://localhost:%d", port),
		"callbackPath": "/oauth/proxy/callback",
	}
	if m.debug {
		logger.Debug("🔐 Enabled OAuth MCP client/proxy for test instance (publicUrl: http://localhost:%d)\n", port)
	}

	// Collect CA certificates from ALL TLS-enabled OAuth servers.
	// The combined bundle is written to musterConfigPath and passed to
	// `muster serve` via --extra-ca-file (wired in startMusterProcess),
	// which augments http.DefaultTransport process-wide so every outbound
	// HTTPS call (OAuth proxy, token exchange, Dex provider) trusts these
	// CAs. This is needed for token exchange to work, where muster needs
	// to call remote OAuth servers (e.g., cluster-b-idp) that use
	// self-signed certs.
	combinedCAFile, err := m.collectAndWriteCACertificates(instanceID, musterConfigPath, logger)
	if err != nil {
		return err
	}
	if combinedCAFile != "" && m.debug {
		logger.Debug("🔒 Combined CA certificate written to %s\n", combinedCAFile)
	}

	// Build the consolidated OAuth config with mcpClient and server sub-sections
	oauthConfig := map[string]interface{}{
		"mcpClient": oauthMCPClientConfig,
	}

	// Check if any mock OAuth server should be used as muster's OAuth server
	// This enables testing of SSO token forwarding with muster's OAuth server protection
	for _, oauthCfg := range config.MockOAuthServers {
		if oauthCfg.UseAsMusterOAuthServer {
			oauthServerConfig := m.buildMusterOAuthServerConfig(oauthCfg, port, instanceID, len(config.Organizations) > 0, logger)
			if oauthServerConfig != nil {
				oauthConfig["server"] = oauthServerConfig
			}
			break // Only one mock server can be used as muster's OAuth server
		}
	}

	// Layer the self-issued token exchange (JWT mode, trusted issuers) onto
	// muster's OAuth server config when a scenario requests it.
	if config.MusterBroker != nil {
		serverConfig, ok := oauthConfig["server"].(map[string]interface{})
		if !ok {
			return fmt.Errorf("muster_broker needs a mock OAuth server with use_as_muster_oauth_server")
		}
		if err := m.applyBrokerConfig(serverConfig, config, port, instanceID, musterConfigPath, logger); err != nil {
			return fmt.Errorf("configure muster_broker: %w", err)
		}
	}

	if ik := m.kubernetesFor(instanceID); ik != nil && ik.callerIssuer != nil {
		oauthConfig["server"] = ik.callerIssuer.oauthConfig(fmt.Sprintf("http://localhost:%d", port))
	}

	aggregatorConfig["oauth"] = oauthConfig

	if len(config.ProviderApps) > 0 {
		apps, err := m.providerAppsConfig(instanceID, config)
		if err != nil {
			return fmt.Errorf("configure provider_apps: %w", err)
		}
		aggregatorConfig["providerApps"] = apps
	}
	return nil
}

// collectAndWriteCACertificates collects CA certificates from the caller issuer and TLS-enabled mock OAuth servers
// and writes them to a combined CA file that muster can trust.
// This is essential for token exchange scenarios where muster needs to call remote OAuth
// servers (like cluster-b-idp) that use self-signed certificates.
func (m *musterInstanceManager) collectAndWriteCACertificates(
	instanceID string,
	musterConfigPath string,
	logger TestLogger,
) (string, error) {
	m.mu.RLock()
	oauthServers := m.mockOAuthServers[instanceID]
	m.mu.RUnlock()

	// Collect all CA certificates
	var combinedCAPEM []byte
	if ik := m.kubernetesFor(instanceID); ik != nil && ik.callerIssuer != nil {
		combinedCAPEM = append(combinedCAPEM, ik.callerIssuer.ca...)
	}
	for serverName, server := range oauthServers {
		if server.IsTLS() {
			caPEM := server.GetCACertPEM()
			if len(caPEM) > 0 {
				combinedCAPEM = append(combinedCAPEM, caPEM...)
				if m.debug {
					logger.Debug("🔒 Collected CA certificate from %s for combined trust store\n", serverName)
				}
			}
		}
	}

	if len(combinedCAPEM) == 0 {
		return "", nil
	}

	// Write combined CA file
	caFile := filepath.Join(musterConfigPath, "mock-oauth-ca.pem")
	if err := os.WriteFile(caFile, combinedCAPEM, 0644); err != nil { //nolint:gosec
		return "", fmt.Errorf("write issuer CA bundle: %w", err)
	}

	return caFile, nil
}

// buildMusterOAuthServerConfig builds the OAuth server configuration for muster
// when using a mock OAuth server as the upstream identity provider.
func (m *musterInstanceManager) buildMusterOAuthServerConfig(
	oauthCfg MockOAuthServerConfig,
	port int,
	instanceID string,
	hasOrganizations bool,
	logger TestLogger,
) map[string]interface{} {
	// Get the mock OAuth server info (should already be started)
	m.mu.RLock()
	oauthServers := m.mockOAuthServers[instanceID]
	m.mu.RUnlock()

	if oauthServers == nil {
		return nil
	}

	mockServer, exists := oauthServers[oauthCfg.Name]
	if !exists {
		return nil
	}

	issuerURL := mockServer.GetIssuerURL()

	// Build Dex config with the issuer URL
	dexConfig := map[string]interface{}{
		"issuerUrl":    issuerURL,
		"clientId":     oauthCfg.ClientID,
		"clientSecret": oauthCfg.ClientSecret,
	}
	if hasOrganizations && oauthCfg.Issuer == "" {
		// The harness-generated issuer serves its signed keys on loopback.
		dexConfig["allowPrivateIPJWKS"] = true
	}
	if oauthCfg.DexConnectorID != "" {
		dexConfig["connectorId"] = oauthCfg.DexConnectorID
	}
	if len(oauthCfg.DexIdentityCheckConnectors) > 0 {
		dexConfig["identityCheckConnectors"] = oauthCfg.DexIdentityCheckConnectors
	}

	// The combined CA bundle (written by configureOAuthForInstance) is passed
	// to `muster serve` via --extra-ca-file, which augments the process-wide
	// http.DefaultTransport. The Dex provider inherits that, so no per-config
	// caFile is required here.

	if m.debug {
		logger.Debug("🔐 Enabled muster OAuth server with mock provider (issuer: %s)\n", issuerURL)
	}

	return map[string]interface{}{
		keyEnabled: true,
		"baseUrl":  fmt.Sprintf("http://localhost:%d", port),
		"provider": "dex", // Mock server acts like Dex
		"dex":      dexConfig,
		"storage":  map[string]interface{}{"type": "memory"},
		"trustedIssuers": []map[string]interface{}{{
			keyIssuer: issuerURL, "jwksUrl": issuerURL + "/jwks", "allowPrivateIPJWKS": true,
		}},
		"allowPublicClientRegistration": true, // Allow dynamic client registration for testing
	}
}

// generateConfigFilesWithMocks generates configuration files with mock HTTP server information
func (m *musterInstanceManager) generateConfigFilesWithMocks(configPath string, config *MusterPreConfiguration, port int, mockHTTPServers map[string]*MockHTTPServerInfo, instanceID string, logger TestLogger) error {
	// Create muster subdirectory - this is where muster serve will look for configs
	musterConfigPath := filepath.Join(configPath, "muster")

	// Validate that we're working with an absolute path to prevent directory creation in wrong location
	if !filepath.IsAbs(musterConfigPath) {
		return fmt.Errorf("muster config path is not absolute: %s", musterConfigPath)
	}

	// Only create the main muster config directory
	if err := os.MkdirAll(musterConfigPath, 0755); err != nil { //nolint:gosec
		return fmt.Errorf("failed to create muster config directory: %w", err)
	}

	// Create mocks directory for mock configurations (only if needed)
	if config != nil && len(config.MCPServers) > 0 {
		if err := os.MkdirAll(filepath.Join(configPath, "mocks"), 0755); err != nil { //nolint:gosec
			return fmt.Errorf("failed to create mocks directory: %w", err)
		}
	}

	// Generate main config.yaml in muster subdirectory
	aggregatorConfig := map[string]interface{}{
		"host":      "localhost",
		"port":      port,
		"transport": "streamable-http",
		keyEnabled:  true,
	}

	// Kubernetes callers and scenarios with mock providers authenticate through OAuth.
	if config != nil && (len(config.MockOAuthServers) > 0 || usesScenarioCaller(config)) {
		if err := m.configureOAuthForInstance(aggregatorConfig, config, port, instanceID, musterConfigPath, logger); err != nil {
			return err
		}
	}
	// The organizations' principals, on muster's OAuth server.
	if config != nil && len(config.Organizations) > 0 {
		oauth, _ := aggregatorConfig["oauth"].(map[string]interface{})
		server, ok := oauth["server"].(map[string]interface{})
		if !ok {
			return fmt.Errorf("organizations need muster's OAuth server on a mock Dex (use_as_muster_oauth_server)")
		}
		server["organizationPrincipals"] = organizationPrincipalsConfig(config)
		if audiences := principalAudiencesConfig(config, mockHTTPServers); len(audiences) > 0 {
			server["principalAudiences"] = audiences
		}
	}

	// Point every backed store at the instance's Valkey stand-in when the
	// scenario runs on valkey storage (after the OAuth config, whose default
	// server block says memory).
	m.applyStorageConfig(aggregatorConfig, instanceID)

	mainConfig := map[string]interface{}{
		"aggregator": aggregatorConfig,
		"logging": map[string]interface{}{
			"level": "debug",
		},
	}

	// Apply custom main config if provided
	if config != nil && config.MainConfig != nil {
		for key, value := range config.MainConfig.Config {
			if overrides, ok := toStringMap(value); key == "aggregator" && ok {
				maps.Copy(aggregatorConfig, overrides)
				continue
			}
			mainConfig[key] = value
		}
	}

	// Organizations' mocks are reached through the harness's proxy under a
	// listed private address (organizationEgress).
	if usesOrganizationServers(config) {
		if err := applyOrganizationEgress(mainConfig, musterConfigPath); err != nil {
			return err
		}
	}

	// Kubernetes mode is the scenario's declared mode, so it is applied after
	// the custom main config: kubernetes: true and the instance's namespace.
	m.applyModeConfig(mainConfig, instanceID)

	configFile := filepath.Join(musterConfigPath, "config.yaml")
	if err := m.writeYAMLFile(configFile, mainConfig, logger); err != nil {
		return fmt.Errorf("failed to write main config: %w", err)
	}

	if m.debug {
		// Show the generated config
		configContent, _ := os.ReadFile(configFile) //nolint:gosec
		logger.Debug("📋 Generated config.yaml:\n%s\n", string(configContent))
	}

	// Generate configuration files if config is provided
	if config != nil {
		// Where the MCPServer and Workflow definitions go. In filesystem mode
		// muster reads them from its config directory. In Kubernetes mode they
		// are rendered next to it, into crs/, and applied to the API server
		// from there: the config directory muster serve gets must hold no
		// definitions, so a process that fell back to the filesystem (#1143)
		// finds it empty, the way an installation's does.
		definitionsRoot := m.definitionsRoot(configPath, instanceID)

		// Generate MCP server CRDs for the new unified client
		if len(config.MCPServers) > 0 {
			// Create directory structure for CRDs: mcpservers/ (no namespace subdirectory)
			crdDir := filepath.Join(definitionsRoot, "mcpservers")
			if err := os.MkdirAll(crdDir, 0755); err != nil { //nolint:gosec
				return fmt.Errorf("failed to create MCPServer CRD directory %s: %w", crdDir, err)
			}

			for _, mcpServer := range config.MCPServers {
				tools, hasMockTools := mcpServer.Config["tools"]
				serverType, hasType := mcpServer.Config["type"].(string)

				// Check if this is a mock HTTP server (URL-based with tools)
				if hasMockTools && hasType && (serverType == "sse" || serverType == "streamable-http") && mockHTTPServers != nil {
					// Use the pre-started mock HTTP server
					mockInfo, exists := mockHTTPServers[mcpServer.Name]
					if !exists {
						return fmt.Errorf("mock HTTP server info not found for %s", mcpServer.Name)
					}

					// Create MCPServer CRD pointing to the mock HTTP server
					spec := map[string]interface{}{
						"type":      serverType,
						"autoStart": true,
						"url":       mockInfo.Endpoint,
					}
					applyMockSpecOptions(spec, mcpServer.Config)

					// Handle SSO configuration from oauth config
					if oauthConfig, hasOAuth := mcpServer.Config["oauth"].(map[string]interface{}); hasOAuth {
						authConfig := make(map[string]interface{})

						// If oauth.forward_token is specified, add auth.forwardToken to the CRD
						// This enables SSO token forwarding for this server
						if forwardToken, hasForwardToken := oauthConfig["forward_token"].(bool); hasForwardToken && forwardToken {
							authConfig["forwardToken"] = true
							if m.debug {
								logger.Debug("🔐 Enabling token forwarding for MCPServer %s\n", mcpServer.Name)
							}
						}
						// oauth.forward_identity adds auth.forwardIdentity: the session's ID
						// token next to the pinned grant (needs pin_authorization_server).
						if forwardIdentity, ok := oauthConfig["forward_identity"].(bool); ok && forwardIdentity {
							authConfig["forwardIdentity"] = true
						}

						// If oauth.token_exchange is specified, add auth.tokenExchange to the CRD
						// This enables SSO via RFC 8693 token exchange for cross-cluster SSO
						if tokenExchange, hasTokenExchange := oauthConfig["token_exchange"].(map[string]interface{}); hasTokenExchange {
							tokenExchangeConfig := map[string]interface{}{
								keyEnabled: true,
							}

							// Handle dex_token_endpoint - can be explicit URL or reference to OAuth server
							if dexEndpoint, ok := tokenExchange["dex_token_endpoint"].(string); ok {
								tokenExchangeConfig["dexTokenEndpoint"] = dexEndpoint
							} else if oauthServerRef, ok := tokenExchange["oauth_server_ref"].(string); ok {
								// Resolve token endpoint from referenced OAuth server
								m.mu.RLock()
								oauthServers := m.mockOAuthServers[instanceID]
								m.mu.RUnlock()
								if oauthServers != nil {
									if oauthServer, ok := oauthServers[oauthServerRef]; ok {
										tokenExchangeConfig["dexTokenEndpoint"] = oauthServer.GetIssuerURL() + "/token"
										if m.debug {
											logger.Debug("🔐 Resolved token exchange endpoint from %s: %s/token\n",
												oauthServerRef, oauthServer.GetIssuerURL())
										}
									}
								}
							}

							if connectorID, ok := tokenExchange["connector_id"].(string); ok {
								tokenExchangeConfig["connectorId"] = connectorID
							}
							if scopes, ok := tokenExchange["scopes"].(string); ok {
								tokenExchangeConfig["scopes"] = scopes
							}
							// Handle expected_issuer for proxied access scenarios
							// This allows tests to specify a different issuer than the access URL
							if expectedIssuer, ok := tokenExchange["expected_issuer"].(string); ok {
								tokenExchangeConfig["expectedIssuer"] = expectedIssuer
								if m.debug {
									logger.Debug("🔐 Using explicit expectedIssuer for %s: %s\n",
										mcpServer.Name, expectedIssuer)
								}
							}
							authConfig["tokenExchange"] = tokenExchangeConfig
							if m.debug {
								logger.Debug("🔐 Enabling token exchange for MCPServer %s (connector: %v)\n",
									mcpServer.Name, tokenExchange["connector_id"])
							}
						}

						// oauth.pin_authorization_server / oauth.grant_scope pin the
						// referenced mock OAuth server as the MCPServer's authorization
						// server (spec.auth.authorizationServer). grant_scope "subject"
						// files the grant under the person instead of the login
						// session, which is how GitHub-style connectors are configured;
						// pin_endpoints_ref adds another mock server's authorize and
						// token endpoints (the GitHub shape: explicit endpoints, no
						// discovery). A github-profile server implies all three unless
						// the block says otherwise. pin_identity_path pins under an
						// identity other than the server's issuer (a GitHub App under
						// its own identity) and expected_issuer_ref names the server
						// whose issuer the callback's `iss` then has to carry.
						ref, _ := oauthConfig["mock_oauth_server_ref"].(string)
						pin := resolveAuthorizationServerPin(oauthConfig, referencedProfileBundle(config, ref))
						grantScope, endpointsRef := pin.GrantScope, pin.EndpointsRef
						if pin.Pin {
							m.mu.RLock()
							oauthServer, found := m.mockOAuthServers[instanceID][ref]
							endpoints, endpointsFound := m.mockOAuthServers[instanceID][endpointsRef]
							expectedIssuerServer, expectedIssuerFound := m.mockOAuthServers[instanceID][pin.ExpectedIssuerRef]
							m.mu.RUnlock()
							if !found {
								return fmt.Errorf("mcp server %s: pinning the authorization server needs oauth.mock_oauth_server_ref to name a running mock OAuth server, got %q",
									mcpServer.Name, ref)
							}
							// The pin opts out of RFC 9728 discovery, so the scope the
							// backend requires has to travel with it.
							authorizationServer := map[string]interface{}{
								keyIssuer: oauthServer.GetIssuerURL() + pin.IdentityPath,
							}
							if pin.ExpectedIssuerRef != "" {
								if !expectedIssuerFound {
									return fmt.Errorf("mcp server %s: oauth.expected_issuer_ref names no running mock OAuth server: %q",
										mcpServer.Name, pin.ExpectedIssuerRef)
								}
								authorizationServer["expectedIssuer"] = expectedIssuerServer.GetIssuerURL()
							}
							if grantScope != "" {
								authorizationServer["grantScope"] = grantScope
							}
							if scope, ok := oauthConfig["scope"].(string); ok && scope != "" {
								authorizationServer["scopes"] = scope
							}
							if endpointsRef != "" {
								if !endpointsFound {
									return fmt.Errorf("mcp server %s: oauth.pin_endpoints_ref names no running mock OAuth server: %q",
										mcpServer.Name, endpointsRef)
								}
								authorizationServer["authorizationEndpoint"] = endpoints.GetIssuerURL() + "/authorize"
								authorizationServer["tokenEndpoint"] = endpoints.GetIssuerURL() + "/token"
							}
							authConfig["type"] = "oauth"
							authConfig["authorizationServer"] = authorizationServer
							if m.debug {
								logger.Debug("🔐 Pinning authorization server %s (grantScope=%q, endpoints from %q, expectedIssuer=%v) for MCPServer %s\n",
									authorizationServer[keyIssuer], grantScope, endpointsRef, authorizationServer["expectedIssuer"], mcpServer.Name)
							}
						}

						// oauth.auth_grant_scope sets spec.auth.grantScope (and type
						// oauth) without pinning anything: the server discovers its
						// authorization server through RFC 9728 and "subject" files
						// the grant of the discovered issuer under the person -- the
						// connector the developer portal registers.
						if authGrantScope, ok := oauthConfig["auth_grant_scope"].(string); ok && authGrantScope != "" {
							authConfig["type"] = "oauth"
							authConfig["grantScope"] = authGrantScope
							if m.debug {
								logger.Debug("🔐 Setting spec.auth.grantScope=%q for MCPServer %s\n", authGrantScope, mcpServer.Name)
							}
						}

						// oauth.principal_audience: muster calls the server as the
						// principal of its namespace with a token for this audience
						// (spec.auth.principalAudience, giantswarm/muster#1730).
						if audience, ok := oauthConfig["principal_audience"].(string); ok && audience != "" {
							authConfig["principalAudience"] = audience
						}

						if len(authConfig) > 0 {
							spec["auth"] = authConfig
						}
					}

					mcpServerCRD := map[string]interface{}{
						keyAPIVersion: musterAPIVersion,
						"kind":        kindMCPServer,
						keyMetadata:   mcpServerMetadata(mcpServer),
						"spec":        spec,
					}

					if m.debug {
						logger.Debug("🌐 MCPServer CRD for %s (HTTP mock): %+v\n", mcpServer.Name, mcpServerCRD)
					}

					// Save MCPServer CRD
					filename := filepath.Join(crdDir, mcpServer.Name+".yaml")
					if err := m.writeYAMLFile(filename, mcpServerCRD, logger); err != nil {
						return fmt.Errorf("failed to write MCPServer CRD %s: %w", mcpServer.Name, err)
					}

					if m.debug {
						logger.Debug("🌐 Created HTTP mock MCPServer CRD %s with %d tools (endpoint: %s)\n",
							mcpServer.Name, len(tools.([]interface{})), mockInfo.Endpoint)
					}
				} else if hasMockTools {
					// Stdio-based mock server (existing behavior)
					musterPath, err := m.getMusterBinaryPath()
					if err != nil {
						return fmt.Errorf("failed to get muster binary path: %w", err)
					}

					// Create MCPServer CRD for the unified client (filesystem mode)
					mockConfigFile := filepath.Join(configPath, "mocks", mcpServer.Name+".yaml")

					// Create MCPServer CRD structure
					stdioSpec := map[string]interface{}{
						"type":      "stdio",
						"autoStart": true,
						"command":   musterPath,
						"args":      []string{"test", "--mock-mcp-server", "--mock-config", mockConfigFile},
					}
					applyMockSpecOptions(stdioSpec, mcpServer.Config)
					mcpServerCRD := map[string]interface{}{
						keyAPIVersion: musterAPIVersion,
						"kind":        kindMCPServer,
						keyMetadata:   mcpServerMetadata(mcpServer),
						"spec":        stdioSpec,
					}

					if m.debug {
						logger.Debug("🧪 MCPServer CRD for %s: %+v\n", mcpServer.Name, mcpServerCRD)
						logger.Debug("🧪 Tools config for %s: %+v\n", mcpServer.Name, mcpServer.Config)
					}

					// Save MCPServer CRD (what the unified client reads)
					filename := filepath.Join(crdDir, mcpServer.Name+".yaml")
					if err := m.writeYAMLFile(filename, mcpServerCRD, logger); err != nil {
						return fmt.Errorf("failed to write MCPServer CRD %s: %w", mcpServer.Name, err)
					}

					// Save mock tools config to mocks directory (what mock server reads)
					if err := m.writeYAMLFile(mockConfigFile, mcpServer.Config, logger); err != nil {
						return fmt.Errorf("failed to write mock config %s: %w", mcpServer.Name, err)
					}

					if m.debug {
						logger.Debug("🧪 Created mock MCPServer CRD %s with %d tools\n", mcpServer.Name, len(tools.([]interface{})))
					}
				} else {
					// For regular servers, convert Config to MCPServer CRD format.
					// expect_ready is the harness's readiness knob, not a spec field.
					spec := make(map[string]interface{}, len(mcpServer.Config))
					for key, value := range mcpServer.Config {
						if key != "expect_ready" {
							spec[key] = value
						}
					}
					mcpServerCRD := map[string]interface{}{
						keyAPIVersion: musterAPIVersion,
						"kind":        kindMCPServer,
						keyMetadata:   mcpServerMetadata(mcpServer),
						"spec":        spec,
					}

					filename := filepath.Join(crdDir, mcpServer.Name+".yaml")
					if err := m.writeYAMLFile(filename, mcpServerCRD, logger); err != nil {
						return fmt.Errorf("failed to write MCPServer CRD %s: %w", mcpServer.Name, err)
					}
				}
			}
		}

		// Generate workflow CRDs in muster subdirectory (only if workflows exist)
		if len(config.Workflows) > 0 {
			// Create directory structure for CRDs: workflows/ (no namespace subdirectory)
			crdDir := filepath.Join(definitionsRoot, "workflows")
			if err := os.MkdirAll(crdDir, 0755); err != nil { //nolint:gosec
				return fmt.Errorf("failed to create Workflow CRD directory %s: %w", crdDir, err)
			}

			for _, workflow := range config.Workflows {
				// Create Workflow CRD structure with proper conversion
				metadata := map[string]interface{}{
					"name":       workflow.Name,
					keyNamespace: "default",
				}
				if len(workflow.Labels) > 0 {
					labels := make(map[string]interface{}, len(workflow.Labels))
					for k, v := range workflow.Labels {
						labels[k] = v
					}
					metadata["labels"] = labels
				}
				workflowCRD := map[string]interface{}{
					keyAPIVersion: musterAPIVersion,
					"kind":        "Workflow",
					keyMetadata:   metadata,
					"spec":        m.convertWorkflowConfigToCRDSpec(workflow.Config),
				}

				filename := filepath.Join(crdDir, workflow.Name+".yaml")
				if err := m.writeYAMLFile(filename, workflowCRD, logger); err != nil {
					return fmt.Errorf("failed to write Workflow CRD %s: %w", workflow.Name, err)
				}

				if m.debug {
					logger.Debug("📋 Created Workflow CRD %s\n", workflow.Name)
				}
			}
		}

		// Generate service configs in muster subdirectory (only if services exist)
		if len(config.Services) > 0 {
			// Create services directory only when needed
			servicesDir := filepath.Join(musterConfigPath, "services")
			if err := os.MkdirAll(servicesDir, 0755); err != nil { //nolint:gosec
				return fmt.Errorf("failed to create services directory: %w", err)
			}

			for _, service := range config.Services {
				filename := filepath.Join(servicesDir, service.Name+".yaml")
				if err := m.writeYAMLFile(filename, service.Config, logger); err != nil {
					return fmt.Errorf("failed to write service config %s: %w", service.Name, err)
				}
			}
		}
	}

	return nil
}

// extractExpectedToolsWithHTTPMocks extracts expected tool names from the configuration,
// including tools from HTTP mock servers, and for every family-grouped tool the
// members it is expected on (exposed name -> server names).
// Note: OAuth-protected servers are excluded since their tools won't be available until authenticated.
func (m *musterInstanceManager) extractExpectedToolsWithHTTPMocks(config *MusterPreConfiguration, mockHTTPServers map[string]*MockHTTPServerInfo) ([]string, map[string][]string) {
	if config == nil {
		return []string{}, nil
	}

	var expectedTools []string
	familyMembers := map[string][]string{}

	// Identify family groups whose members would fall back to per-server
	// prefixing: same family.name but diverging family.instanceArg, or, for
	// one (family.name, tool.name), a member outside the largest input-schema
	// group (toolset.SplitFamilyTool, the aggregator's rule). For those,
	// expect x_<server>_<tool> instead of x_<family.name>_<tool>.
	familyArgs := map[string]string{}       // family name -> first-seen instanceArg
	familyArgDivergent := map[string]bool{} // family name -> true when args disagree
	type toolKey struct{ family, name string }
	type memberTools struct {
		servers []string
		tools   []mcp.Tool
	}
	toolMembers := map[toolKey]*memberTools{}
	for _, mcpServer := range config.MCPServers {
		family, ok := mcpServer.Config["family"].(map[string]interface{})
		if !ok {
			continue
		}
		familyName, _ := family["name"].(string)
		if familyName == "" {
			continue
		}
		instanceArg, _ := family["instanceArg"].(string)
		if prev, seen := familyArgs[familyName]; seen && prev != instanceArg {
			familyArgDivergent[familyName] = true
		} else if !seen {
			familyArgs[familyName] = instanceArg
		}
		if tools, hasTools := mcpServer.Config["tools"]; hasTools {
			if toolsList, ok := tools.([]interface{}); ok {
				for _, tool := range toolsList {
					toolMap, ok := tool.(map[string]interface{})
					if !ok {
						continue
					}
					name, _ := toolMap["name"].(string)
					if name == "" {
						continue
					}
					key := toolKey{family: familyName, name: name}
					if toolMembers[key] == nil {
						toolMembers[key] = &memberTools{}
					}
					toolMembers[key].servers = append(toolMembers[key].servers, mcpServer.Name)
					toolMembers[key].tools = append(toolMembers[key].tools, mockToolSchema(toolMap))
				}
			}
		}
	}
	toolDivergent := map[toolKey]map[string]bool{} // members outside the family tool's schema group
	for key, members := range toolMembers {
		_, rest := toolset.SplitFamilyTool(members.servers, members.tools)
		for _, server := range rest.Servers {
			if toolDivergent[key] == nil {
				toolDivergent[key] = map[string]bool{}
			}
			toolDivergent[key][server] = true
		}
	}

	// Extract tools from MCP server configurations
	for _, mcpServer := range config.MCPServers {
		// For OAuth-protected servers, no tools are exposed until authenticated (per ADR-008)
		// Users must use core_auth_login to authenticate
		oauthConfig := m.extractOAuthConfig(mcpServer.Config)
		if oauthConfig != nil && oauthConfig.Required {
			// Per ADR-008: No synthetic auth tools - core_auth_login is always available
			if m.debug {
				m.logger.Debug("🔐 OAuth-protected server %s: no tools until authenticated (use core_auth_login)\n", mcpServer.Name)
			}
			continue
		}

		// Servers opted out of readiness never gate startup on their tools.
		if !serverExpectsReadiness(mcpServer) {
			if m.debug {
				m.logger.Debug("🙈 Server %s: expect_ready=false, not gating readiness on its tools\n", mcpServer.Name)
			}
			continue
		}

		// Family-grouped servers expose tools as x_<family.name>_<tool>; non-
		// family servers use x_<toolPrefix>_<tool>, falling back to the server
		// name when spec.toolPrefix is unset. Mirroring the toolPrefix here
		// matters: without it, readiness waits for a name the aggregator never
		// exposes and the instance never comes up.
		serverPrefix := mcpServer.Name
		if toolPrefix, ok := mcpServer.Config["toolPrefix"].(string); ok && toolPrefix != "" {
			serverPrefix = toolPrefix
		}
		familyName := ""
		familyInstanceArg := ""
		if family, ok := mcpServer.Config["family"].(map[string]interface{}); ok {
			if name, ok := family["name"].(string); ok {
				familyName = name
			}
			if arg, ok := family["instanceArg"].(string); ok {
				familyInstanceArg = arg
			}
		}

		if tools, hasTools := mcpServer.Config["tools"]; hasTools {
			if toolsList, ok := tools.([]interface{}); ok {
				for _, tool := range toolsList {
					if toolMap, ok := tool.(map[string]interface{}); ok {
						if name, ok := toolMap["name"].(string); ok {
							// A tool the server's approval blocks is never
							// listed, so readiness must not wait for it.
							if mockApprovalBlocks(mcpServer.Config, name) {
								continue
							}
							var prefixedName string
							// instanceArg colliding with a declared tool
							// property causes the aggregator to fall back to
							// per-server prefixing for that tool. Mirror the
							// production logic here so readiness checks
							// expect the same exposed name.
							instanceArgCollides := false
							if familyInstanceArg != "" {
								if schema, ok := toolMap["input_schema"].(map[string]interface{}); ok {
									if props, ok := schema["properties"].(map[string]interface{}); ok {
										_, instanceArgCollides = props[familyInstanceArg]
									}
								}
							}
							grouped := familyName != "" &&
								!familyArgDivergent[familyName] &&
								!toolDivergent[toolKey{family: familyName, name: name}][mcpServer.Name] &&
								!instanceArgCollides
							if grouped {
								prefixedName = fmt.Sprintf("x_%s_%s", familyName, name)
								familyMembers[prefixedName] = append(familyMembers[prefixedName], mcpServer.Name)
							} else {
								prefixedName = fmt.Sprintf("x_%s_%s", serverPrefix, name)
							}
							expectedTools = append(expectedTools, prefixedName)
						}
					}
				}
			}
		}
	}

	if m.debug && len(expectedTools) > 0 {
		m.logger.Debug("🎯 Extracted expected tools from configuration (including HTTP mocks): %v\n", expectedTools)
	}

	return expectedTools, familyMembers
}

// mockToolSchema returns the name and input schema a mock server's tool
// entry declares, as the aggregator receives them.
func mockToolSchema(toolMap map[string]interface{}) mcp.Tool {
	name, _ := toolMap["name"].(string)
	tool := mcp.Tool{Name: name}
	if schema, ok := toolMap["input_schema"]; ok {
		if raw, err := json.Marshal(schema); err == nil {
			tool.RawInputSchema = raw
		}
	}
	return tool
}

// Cleanup cleans up all temporary directories created by this manager
func (m *musterInstanceManager) Cleanup() error {
	if err := m.controlPlane.stop(); err != nil {
		m.logger.Debug("⚠️  Failed to stop the control plane: %v\n", err)
	}
	if err := m.stopPostgresServer(); err != nil {
		m.logger.Info("⚠️  %v\n", err)
	}
	if m.tempDir != "" && !m.keepTempConfig {
		return os.RemoveAll(m.tempDir)
	}
	if m.keepTempConfig && m.debug {
		m.logger.Debug("🔍 Keeping temporary directory for debugging: %s\n", m.tempDir)
	}
	return nil
}

// serverExpectsReadiness reports whether instance readiness should gate on
// this pre-configured server (its state and its tools). Scenarios opt a
// server out with expect_ready: false when it only exists as a network
// target -- e.g. the SSE mock the transport-detection scenario probes:
// muster's SSE session/tool aggregation is not reliable enough to gate on
// (the standing reason mcpserver-sse-tool-call-lifecycle.yaml is skipped),
// and the scenario only needs the mock's HTTP endpoint up, which the
// harness already waits for when starting it. A server pre-configured with
// suspended: true never gates either: muster must not start it, so neither
// its state nor its tools can become ready.
func serverExpectsReadiness(mcpServer MCPServerConfig) bool {
	// An organization's server connects on its principal's session, or on a
	// person's with their grant of its grantApp: never on the harness's own
	// session at start.
	if mockServerSuspended(mcpServer.Config) || mcpServer.Namespace != "" || principalAudienceOf(mcpServer.Config) != "" {
		return false
	}
	expectReady, ok := mcpServer.Config["expect_ready"].(bool)
	return !ok || expectReady
}

// mockServerSuspended reports whether a pre-configured mock server's config
// asks for spec.suspended: true, i.e. a server muster boots with but must
// keep down until a scenario step resumes it.
func mockServerSuspended(cfg map[string]interface{}) bool {
	suspended, ok := cfg["suspended"].(bool)
	return ok && suspended
}

// applyMockSpecOptions copies the optional MCPServer spec fields a mock
// server's config may carry -- toolPrefix, family, headers, suspended and
// approval -- onto the spec the harness writes for it (HTTP and stdio mocks
// alike).
func applyMockSpecOptions(spec map[string]interface{}, cfg map[string]interface{}) {
	if toolPrefix, ok := cfg["toolPrefix"].(string); ok && toolPrefix != "" {
		spec["toolPrefix"] = toolPrefix
	}
	if headers, ok := cfg["headers"].(map[string]interface{}); ok && len(headers) > 0 {
		spec["headers"] = headers
	}
	if family, ok := cfg["family"].(map[string]interface{}); ok {
		spec["family"] = family
	}
	if mockServerSuspended(cfg) {
		spec["suspended"] = true
	}
	if approval, ok := cfg["approval"].(map[string]interface{}); ok {
		spec["approval"] = approval
	}
}

// mockApprovalBlocks reports whether a pre-configured mock server's
// spec.approval blocks its tool named tool: its own entry, else the rule.
func mockApprovalBlocks(cfg map[string]interface{}, tool string) bool {
	approval, _ := cfg["approval"].(map[string]interface{})
	tools, _ := approval["tools"].(map[string]interface{})
	if setting, ok := tools[tool].(string); ok {
		return setting == "Block"
	}
	rule, _ := approval["rule"].(string)
	return rule == "Block"
}

// extractExpectedMCPServers extracts all MCP server names from the configuration.
// This includes OAuth-protected servers that may be in "auth_required" state.
// The returned list is used by WaitForReady to ensure servers are registered before tests run.
func (m *musterInstanceManager) extractExpectedMCPServers(config *MusterPreConfiguration) []string {
	if config == nil {
		return []string{}
	}

	var expectedServers []string

	// Extract all MCP server names from configuration
	for _, mcpServer := range config.MCPServers {
		// Servers opted out of readiness (expect_ready: false) are registered
		// and started but never gate readiness -- see extractExpectedToolsWithHTTPMocks.
		if serverExpectsReadiness(mcpServer) {
			expectedServers = append(expectedServers, mcpServer.Name)
		}
	}

	if m.debug && len(expectedServers) > 0 {
		m.logger.Debug("🎯 Extracted expected MCP servers from configuration: %v\n", expectedServers)
	}

	return expectedServers
}

// extractExpectedMCPServersFromInstance extracts expected MCP server names from instance configuration
func (m *musterInstanceManager) extractExpectedMCPServersFromInstance(instance *MusterInstance) []string {
	// Return the MCP servers stored during instance creation
	return instance.ExpectedMCPServers
}

// extractExpectedWorkflowsFromInstance extracts expected Workflow names from instance configuration.
// Currently returns empty as pre-configuration isn't stored with running instances.
// Tests that need to verify specific workflows should use explicit assertions in steps.
func (m *musterInstanceManager) extractExpectedWorkflowsFromInstance(_ *MusterInstance) []string {
	return []string{}
}

// checkMCPServersAvailability returns a map of server name to state for all
// registered servers, including servers in "Auth Required" state
// (OAuth-protected servers).
func (m *musterInstanceManager) checkMCPServersAvailability(client MCPTestClient, ctx context.Context) (map[string]string, error) {
	// showAll includes servers in "Failed" state, which core_mcpserver_list hides
	// by default; without it a failed server is indistinguishable from one that
	// has not registered yet, and the readiness loop waits out the full timeout
	// with no state to report.
	result, err := client.CallTool(ctx, "core_mcpserver_list", map[string]interface{}{"showAll": true})
	if err != nil {
		return nil, fmt.Errorf("failed to call core_mcpserver_list: %w", err)
	}

	serverStates := make(map[string]string)

	// Parse the response to extract server names and states.
	// The response structure is: {"mcpServers": [...]}
	jsonStr := ""

	// Method 1: Try reflection to access the Content field dynamically
	resultValue := reflect.ValueOf(result)
	if resultValue.Kind() == reflect.Pointer {
		resultValue = resultValue.Elem()
	}

	if resultValue.Kind() == reflect.Struct {
		contentField := resultValue.FieldByName("Content")
		if contentField.IsValid() && contentField.Kind() == reflect.Slice && contentField.Len() > 0 {
			firstContent := contentField.Index(0)
			if firstContent.Kind() == reflect.Struct {
				textField := firstContent.FieldByName("Text")
				if textField.IsValid() && textField.Kind() == reflect.String {
					jsonStr = textField.String()
				}
			}
		}
	}

	// Method 2: If reflection didn't work, try marshaling and parsing the JSON representation
	if jsonStr == "" {
		if resultBytes, err := json.Marshal(result); err == nil {
			var tempMap map[string]interface{}
			if err := json.Unmarshal(resultBytes, &tempMap); err == nil {
				if content, exists := tempMap["content"]; exists {
					if contentArray, ok := content.([]interface{}); ok && len(contentArray) > 0 {
						if contentItem, ok := contentArray[0].(map[string]interface{}); ok {
							if textContent, exists := contentItem["text"]; exists {
								if textStr, ok := textContent.(string); ok {
									jsonStr = textStr
								}
							}
						}
					}
				}
			}
		}
	}

	// Parse the extracted JSON string
	if jsonStr != "" {
		var response map[string]interface{}
		if err := json.Unmarshal([]byte(jsonStr), &response); err == nil {
			if mcpServers, exists := response["mcpServers"]; exists {
				if serverArray, ok := mcpServers.([]interface{}); ok {
					for _, server := range serverArray {
						if serverMap, ok := server.(map[string]interface{}); ok {
							name, _ := serverMap["name"].(string)
							state, _ := serverMap["state"].(string)
							if name != "" {
								serverStates[name] = state
							}
						}
					}
				}
			}
		} else if m.debug {
			m.logger.Debug("🔍 Failed to parse JSON from core_mcpserver_list: %v, content: %s\n", err, jsonStr)
		}
	}

	return serverStates, nil
}

// mcpServerStateIsReady returns true when a server has reached a stable
// post-start state and tests can rely on it. Until then RegisterPendingAuth may
// not have run for OAuth-protected servers, causing core_auth_login to return
// "Server not found". This is an allowlist rather than a transient-state denylist:
// the reconciler writes "Disconnected"/"Stopped" for a registered-but-not-yet-started
// service, so a denylist would pass readiness inside the startup window, and any
// unknown future state fails closed (wait, then time out with the state visible)
// instead of silently counting as ready.
//
// Note: mock pre-configured servers hardcode autoStart=true and will always reach
// one of these states. Regular pre-configured servers without autoStart=true
// (autoStart defaults to false) will never start and readiness will time out.
func mcpServerStateIsReady(state string) bool {
	switch musterv1alpha1.MCPServerStateValue(state) {
	case musterv1alpha1.MCPServerStateRunning,
		musterv1alpha1.MCPServerStateConnected,
		musterv1alpha1.MCPServerStateAuthRequired,
		musterv1alpha1.MCPServerStateAwaitingSession:
		return true
	default:
		return false
	}
}

// findMissingMCPServers returns MCP servers that are expected but either absent
// or not yet in a ready state. Servers that are present but not ready are
// annotated with their current state so timeout reports show why they were
// not counted as ready.
func (m *musterInstanceManager) findMissingMCPServers(expectedServers []string, serverStates map[string]string) []string {
	var missing []string

	for _, expected := range expectedServers {
		state, found := serverStates[expected]
		switch {
		case !found:
			missing = append(missing, expected)
		case state == "":
			missing = append(missing, fmt.Sprintf("%s (no state reported)", expected))
		case !mcpServerStateIsReady(state):
			missing = append(missing, fmt.Sprintf("%s (state: %s)", expected, state))
		}
	}

	return missing
}

// checkWorkflowsAvailability returns the list of available workflows
func (m *musterInstanceManager) checkWorkflowsAvailability(client MCPTestClient, ctx context.Context) ([]string, error) {
	// Use core_workflow_list to get available workflows
	result, err := client.CallTool(ctx, "core_workflow_list", map[string]interface{}{})
	if err != nil {
		return nil, fmt.Errorf("failed to call core_workflow_list: %w", err)
	}

	var workflows []string
	// Parse the response to extract workflow names
	if resultData, ok := result.(map[string]interface{}); ok {
		if workflowList, exists := resultData["workflows"]; exists {
			if workflowArray, ok := workflowList.([]interface{}); ok {
				for _, workflow := range workflowArray {
					if workflowMap, ok := workflow.(map[string]interface{}); ok {
						if name, exists := workflowMap["name"]; exists {
							if nameStr, ok := name.(string); ok {
								workflows = append(workflows, nameStr)
							}
						}
					}
				}
			}
		}
	}

	return workflows, nil
}

// convertWorkflowConfigToCRDSpec converts a raw Workflow config to a CRD spec format
// This handles the conversion of args fields in steps to RawExtension format
func (m *musterInstanceManager) convertWorkflowConfigToCRDSpec(config map[string]interface{}) map[string]interface{} {
	spec := make(map[string]interface{})

	if m.debug {
		m.logger.Debug("📋 Converting Workflow config with %d fields: %v\n", len(config), config)
	}

	// For test scenarios, we can use a simpler conversion that preserves the structure
	// without complex RawExtension processing which can cause stack overflow
	for key, value := range config {
		if m.debug {
			m.logger.Debug("📋 Processing field %s (type: %T): %v\n", key, value, value)
		}

		// Skip the name field as it should only be in metadata, not spec
		if key == "name" {
			if m.debug {
				m.logger.Debug("📋 Skipping name field from spec (should be in metadata only)\n")
			}
			continue
		}

		// Copy fields as-is for test scenarios
		// The actual CRD conversion with RawExtension happens in the workflow adapter
		spec[key] = value
	}

	if m.debug {
		m.logger.Debug("📋 Final converted workflow spec with %d fields: %v\n", len(spec), spec)
	}

	return spec
}

// mcpServerMetadata builds the metadata of a scenario's MCPServer definition:
// the name, the default namespace and, when the scenario declares them, the
// labels a chart would stamp on the resource (e.g.
// agent-platform.giantswarm.io/tool-group), which label-based toolset presets
// select by.
func mcpServerMetadata(mcpServer MCPServerConfig) map[string]interface{} {
	metadata := map[string]interface{}{
		"name":       mcpServer.Name,
		keyNamespace: "default",
	}
	// An organization's server lives in its namespace (applyDefinitions).
	if mcpServer.Namespace != "" {
		metadata[keyNamespace] = organizationNamespace(mcpServer.Namespace)
	}
	if len(mcpServer.Labels) > 0 {
		labels := make(map[string]interface{}, len(mcpServer.Labels))
		for k, v := range mcpServer.Labels {
			labels[k] = v
		}
		metadata["labels"] = labels
	}
	return metadata
}
