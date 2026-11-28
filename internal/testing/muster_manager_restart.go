package testing

import (
	"context"
	"fmt"
	"syscall"
	"time"

	"github.com/giantswarm/muster/v5/internal/clock"
)

// crashExitTimeout bounds the wait for a SIGKILLed muster serve to be
// reaped.
const crashExitTimeout = 10 * time.Second

// RestartInstance stops the instance's muster serve process and starts it
// again on the same configuration directory, ports and environment. The
// Valkey stand-in and every mock MCP and OAuth server keep running with their
// state, so what the new process finds is what a pod finds after a rollout:
// the stores of the old life, backends that never went away. The captured
// output of both lives is one log for instance_logs. Returns once the new
// process is ready by the same standard CreateInstance applies.
func (m *musterInstanceManager) RestartInstance(ctx context.Context, instance *MusterInstance, logger TestLogger) error {
	return m.restartInstance(ctx, instance, logger, false)
}

// restartInstance is RestartInstance; with crash the process is SIGKILLed
// instead of stopped gracefully -- a force-deleted pod, a lost node, an OOM
// kill: no shutdown hook runs, nothing is flushed or drained, connections
// to the backends end mid-request.
func (m *musterInstanceManager) restartInstance(ctx context.Context, instance *MusterInstance, logger TestLogger, crash bool) error {
	if logger == nil {
		logger = m.logger
	}

	m.mu.RLock()
	old := m.processes[instance.ID]
	m.mu.RUnlock()
	if old == nil {
		return fmt.Errorf("instance %s has no running muster serve process to restart", instance.ID)
	}

	if m.debug {
		logger.Debug("🔁 Restarting muster instance %s (PID %d, crash: %t)\n", instance.ID, old.cmd.Process.Pid, crash)
	}
	stop := m.gracefulShutdown
	if crash {
		stop = m.crash
	}
	if err := stop(old, instance.ID, logger); err != nil {
		return fmt.Errorf("failed to stop muster instance %s for restart: %w", instance.ID, err)
	}
	old.logCapture.close()
	prior := old.logCapture.getLogs()

	// The new process must outlive the step that restarted it: ctx is the
	// step's context, and a step with a timeout cancels it as soon as the
	// step returns, which would kill the process right after readiness. The
	// process ends the way the first one did, through DestroyInstance.
	timing := instanceTiming{intervals: instance.Intervals, clockSocket: instance.ClockSocketPath, clockStart: instance.ClockStart, clockOffset: instance.ClockOffset}
	proc, err := m.startMusterProcess(context.WithoutCancel(ctx), instance.ConfigPath, instance.Port, instance.MetricsPort, timing, logger)
	if err != nil {
		m.mu.Lock()
		delete(m.processes, instance.ID)
		m.mu.Unlock()
		instance.Logs = prior
		return fmt.Errorf("failed to start muster instance %s again: %w", instance.ID, err)
	}
	proc.logCapture.setPrior(prior)

	m.mu.Lock()
	m.processes[instance.ID] = proc
	m.mu.Unlock()
	instance.Process = proc.cmd.Process
	instance.StartTime = time.Now()
	instance.Logs = nil

	if m.debug {
		logger.Debug("🔁 muster instance %s started again (PID %d), waiting for readiness\n", instance.ID, proc.cmd.Process.Pid)
	}
	if err := m.WaitForReady(ctx, instance, logger); err != nil {
		return err
	}
	// The new process started at the scenario's offset, so time never ran
	// backwards across the restart (a pod restart does not turn the wall
	// clock back). A binary that ignores the offset would have run on the
	// system time until now: refuse to carry on as if it had not.
	offset, err := clock.RemoteOffset(instance.ClockSocketPath)
	if err != nil {
		return fmt.Errorf("failed to read the clock offset of the restarted instance: %w", err)
	}
	if offset != instance.ClockOffset {
		return fmt.Errorf("the restarted instance's clock is %s ahead, the scenario's %s: muster serve ignores %s", offset, instance.ClockOffset, clock.EnvOffset)
	}
	return nil
}

// crash SIGKILLs the process group of a muster serve process -- the
// process and the stdio servers it runs, as a pod's containers die
// together -- and returns once the process is reaped.
func (m *musterInstanceManager) crash(managedProc *managedProcess, instanceID string, logger TestLogger) error {
	if managedProc.cmd == nil || managedProc.cmd.Process == nil {
		return fmt.Errorf("no process to kill")
	}
	pid := managedProc.cmd.Process.Pid
	if m.debug {
		logger.Debug("💥 SIGKILL to the process group of %s (PID %d)\n", instanceID, pid)
	}
	if err := m.killProcessGroup(pid, syscall.SIGKILL); err != nil {
		return err
	}
	select {
	case <-managedProc.exited:
		return nil
	case <-time.After(crashExitTimeout):
		return fmt.Errorf("muster serve (PID %d) not reaped %s after SIGKILL", pid, crashExitTimeout)
	}
}
