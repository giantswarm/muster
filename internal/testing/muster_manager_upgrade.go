package testing

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/pkg/project"
)

// versionLDFlag is the linker flag that stamps a muster binary's version.
const versionLDFlag = project.Module + "/pkg/project.version"

// selfUpgradeBinaryName is the file the lower-versioned build of the
// checkout is written to, in the run's temporary directory.
const selfUpgradeBinaryName = "muster-upgrade-from-self"

// upgradedSuffix marks the MUSTER_REPLICA_ID of a replica's process after
// test_upgrade_instance: old and new process run side by side for a moment,
// so they need different identities, as a Deployment's old and new pods have.
const upgradedSuffix = "-upgraded"

// lowerVersion returns a version below the binary under test's, without its
// leading "v" (as the release pipeline stamps it): a release vX.Y.Z becomes
// the prerelease X.Y.Z-pre-upgrade, which semver orders before it; anything
// else -- a pseudo-version between tags, a dirty build, dev -- becomes
// 0.0.0-upgrade-from-self, below every real version.
func lowerVersion(underTest string) string {
	version, _, _ := strings.Cut(strings.TrimSpace(underTest), " ")
	v := strings.TrimPrefix(version, "v")
	core, _, _ := strings.Cut(v, "+")
	parts := strings.Split(core, ".")
	release := len(parts) == 3 && !strings.Contains(core, "-")
	for _, p := range parts {
		if p == "" || strings.Trim(p, "0123456789") != "" {
			release = false
		}
	}
	if release {
		return core + "-pre-upgrade"
	}
	return "0.0.0-upgrade-from-self"
}

// buildMusterBinary builds muster from the source in dir into output, with
// ldflags when not empty. The run's environment (GOFLAGS, GOMAXPROCS) caps
// its parallelism.
func buildMusterBinary(dir, output, ldflags string) error {
	args := []string{"build", "-o", output}
	if ldflags != "" {
		args = append(args, "-ldflags", ldflags)
	}
	cmd := exec.Command("go", append(args, ".")...) //nolint:gosec // the harness builds its own checkout
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build in %s: %w: %s", dir, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// findMusterCheckout returns the muster checkout the working directory is
// in, searching upwards.
func findMusterCheckout() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current directory: %w", err)
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if isInMusterSource(dir) {
			return dir, nil
		}
		if filepath.Dir(dir) == dir {
			return "", fmt.Errorf("no muster checkout between %s and the filesystem root", cwd)
		}
	}
}

// UseUpgradeFromBinary names the binary scenarios with upgrade_from:
// previous start on (muster test --upgrade-from, the previous release).
func (m *musterInstanceManager) UseUpgradeFromBinary(path string) {
	m.upgradeFromPath = path
}

// upgradeUnavailableReason says why a scenario's upgrade_from cannot be
// provided by this run, "" when it can: previous needs --upgrade-from.
func (m *musterInstanceManager) upgradeUnavailableReason(config *MusterPreConfiguration) string {
	if config == nil || config.UpgradeFrom != UpgradeFromPrevious || m.upgradeFromPath != "" {
		return ""
	}
	return "pre_configuration.upgrade_from: previous needs the previous release's binary: run muster test --upgrade-from <binary>"
}

// upgradeFromBinary returns the binary an instance whose pre-configuration
// sets upgrade_from starts on, "" for the binary under test: for self the
// checkout built once per run with a lower version, for previous the
// --upgrade-from binary.
func (m *musterInstanceManager) upgradeFromBinary(config *MusterPreConfiguration) (string, error) {
	if config == nil {
		return "", nil
	}
	switch config.UpgradeFrom {
	case UpgradeFromSelf:
		m.selfUpgradeOnce.Do(func() { m.selfUpgrade, m.selfUpgradeErr = m.buildSelfUpgrade() })
		return m.selfUpgrade.Path, m.selfUpgradeErr
	case UpgradeFromPrevious:
		if m.upgradeFromPath == "" {
			return "", fmt.Errorf("%s", m.upgradeUnavailableReason(config))
		}
		if !fileExists(m.upgradeFromPath) {
			return "", fmt.Errorf("--upgrade-from %s: no such binary", m.upgradeFromPath)
		}
		return filepath.Abs(m.upgradeFromPath)
	default:
		return "", nil
	}
}

// buildSelfUpgrade builds the checkout under a version below the binary
// under test's: the rollout the first release with a feature must survive is
// from the build before it.
func (m *musterInstanceManager) buildSelfUpgrade() (ServeBinary, error) {
	underTest, err := m.ServeBinary()
	if err != nil {
		return ServeBinary{}, err
	}
	checkout, err := findMusterCheckout()
	if err != nil {
		return ServeBinary{}, fmt.Errorf("upgrade_from: self builds muster from the checkout: %w", err)
	}
	output := filepath.Join(m.tempDir, selfUpgradeBinaryName)
	version := lowerVersion(underTest.Version)
	if m.debug {
		m.logger.Debug("🔨 Building %s from %s as version %s (the binary under test is %s)\n", selfUpgradeBinaryName, checkout, version, underTest.Version)
	}
	if err := buildMusterBinary(checkout, output, "-X "+versionLDFlag+"="+version); err != nil {
		return ServeBinary{}, fmt.Errorf("upgrade_from: self: %w", err)
	}
	return ServeBinary{Path: output, Version: serveBinaryVersion(output), Source: ServeBinaryBuilt}, nil
}

// replicaUpgrade is what test_upgrade_instance did to one replica.
type replicaUpgrade struct {
	from, to         string
	pidBefore, pidAt int
}

// UpgradeInstance rolls every replica of instance onto the binary under
// test, replica 0 first and one at a time: the new process starts beside
// the old one on new ports, and only once it is ready does the old one stop
// gracefully -- a Deployment's rolling update with a surge of one.
func (m *musterInstanceManager) UpgradeInstance(ctx context.Context, instance *MusterInstance, logger TestLogger) ([]replicaUpgrade, error) {
	if logger == nil {
		logger = m.logger
	}
	views := replicaViews(instance)
	for i, view := range views {
		if view.ServeBinaryPath == "" {
			return nil, fmt.Errorf("%s already runs the binary under test: test_upgrade_instance needs pre_configuration.upgrade_from", replicaNames(views)[i])
		}
	}
	var done []replicaUpgrade
	for i := range views {
		step, err := m.upgradeReplica(ctx, instance, i, logger)
		if err != nil {
			return done, fmt.Errorf("upgrading %s: %w", replicaNames(views)[i], err)
		}
		done = append(done, step)
	}
	return done, nil
}

// upgradeReplica replaces replica index's process with one on the binary
// under test, new ports, a new clock socket and the identity
// <id>-upgraded; ready before the old process stops.
func (m *musterInstanceManager) upgradeReplica(ctx context.Context, instance *MusterInstance, index int, logger TestLogger) (replicaUpgrade, error) {
	view := replicaView(instance, index)
	step := replicaUpgrade{from: view.ReplicaID}
	if view.Process != nil {
		step.pidBefore = view.Process.Pid
	}
	port, err := m.findAvailablePort(instance.ID, logger)
	if err != nil {
		return step, fmt.Errorf("failed to find available port: %w", err)
	}
	metricsPort, err := m.findAvailablePort(instance.ID, logger)
	if err != nil {
		m.releasePort(port, instance.ID, logger)
		return step, fmt.Errorf("failed to find available metrics port: %w", err)
	}
	next := *view
	next.ID = view.ID + "/upgrade"
	next.Port, next.MetricsPort = port, metricsPort
	next.Endpoint = fmt.Sprintf("http://localhost:%d/mcp", port)
	next.ClockSocketPath = clockSocketPath(m.tempDir, port)
	next.ServeBinaryPath = ""
	if view.ReplicaID != "" {
		next.ReplicaID = strings.TrimSuffix(view.ReplicaID, upgradedSuffix) + upgradedSuffix
	}
	abandon := func(proc *managedProcess) {
		if proc != nil {
			_ = m.gracefulShutdown(proc, next.ID, logger)
			proc.logCapture.close()
		}
		m.mu.Lock()
		delete(m.processes, next.ID)
		m.mu.Unlock()
		m.releasePort(port, instance.ID, logger)
		m.releasePort(metricsPort, instance.ID, logger)
	}

	proc, err := m.startMusterProcess(context.WithoutCancel(ctx), serveSpecOf(&next), logger)
	if err != nil {
		abandon(nil)
		return step, err
	}
	m.mu.Lock()
	m.processes[next.ID] = proc
	m.mu.Unlock()
	next.Process, next.StartTime = proc.cmd.Process, time.Now()
	if err := m.WaitForReady(ctx, &next, logger); err != nil {
		abandon(proc)
		return step, fmt.Errorf("the upgraded process is not ready: %w", err)
	}
	if err := verifyClockOffset(&next); err != nil {
		abandon(proc)
		return step, err
	}

	prior, err := m.stopReplicaProcess(view, logger, false)
	if err != nil {
		abandon(proc)
		return step, err
	}
	m.releasePort(view.Port, instance.ID, logger)
	m.releasePort(view.MetricsPort, instance.ID, logger)
	proc.logCapture.setPrior(prior)
	m.mu.Lock()
	delete(m.processes, next.ID)
	m.processes[view.ID] = proc
	m.mu.Unlock()

	view.Port, view.MetricsPort, view.Endpoint = next.Port, next.MetricsPort, next.Endpoint
	view.ClockSocketPath, view.ServeBinaryPath, view.ReplicaID = next.ClockSocketPath, "", next.ReplicaID
	view.Process, view.StartTime, view.Logs = next.Process, next.StartTime, nil
	storeReplicaView(instance, index, view)
	step.to, step.pidAt = view.ReplicaID, view.Process.Pid
	if m.debug {
		logger.Debug("⬆️  %s of %s upgraded onto the binary under test as %s (PID %d -> %d, port %d)\n", step.from, instance.ID, step.to, step.pidBefore, step.pidAt, port)
	}
	return step, nil
}
