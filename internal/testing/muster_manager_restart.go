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
//
// An instance with replicas restarts as a whole: every replica stops, then
// replica 0 starts, ready and (when it elects one) leading, then the others,
// each ready before the next -- the order the instance first started in.
func (m *musterInstanceManager) restartInstance(ctx context.Context, instance *MusterInstance, logger TestLogger, crash bool) error {
	if logger == nil {
		logger = m.logger
	}
	views := replicaViews(instance)
	priors := make([]*InstanceLogs, len(views))
	for i, view := range views {
		prior, err := m.stopReplicaProcess(view, logger, crash)
		if err != nil {
			return err
		}
		priors[i] = prior
	}
	for i, view := range views {
		err := m.startReplicaAgain(ctx, view, priors[i], logger)
		storeReplicaView(instance, i, view)
		if err != nil {
			return err
		}
		if i == 0 && len(views) > 1 {
			if err := m.awaitLeaseHolder(ctx, instance.Namespace, DefaultLeaderLease, view.ReplicaID, logger); err != nil {
				return err
			}
		}
	}
	return nil
}

// stopReplicaProcess stops the muster serve process of an instance or a
// replica view -- SIGKILL with crash, SIGTERM otherwise -- and returns what
// it logged, the prior output of the process that replaces it.
func (m *musterInstanceManager) stopReplicaProcess(view *MusterInstance, logger TestLogger, crash bool) (*InstanceLogs, error) {
	m.mu.RLock()
	old := m.processes[view.ID]
	m.mu.RUnlock()
	if old == nil {
		return nil, fmt.Errorf("instance %s has no running muster serve process to restart", view.ID)
	}

	if m.debug {
		logger.Debug("🔁 Stopping muster instance %s (PID %d, crash: %t)\n", view.ID, old.cmd.Process.Pid, crash)
	}
	stop := m.gracefulShutdown
	if crash {
		stop = m.crash
	}
	if err := stop(old, view.ID, logger); err != nil {
		return nil, fmt.Errorf("failed to stop muster instance %s for restart: %w", view.ID, err)
	}
	old.logCapture.close()
	return old.logCapture.getLogs(), nil
}

// startReplicaAgain starts the muster serve process of an instance or a
// replica view again, on its ports and environment and at the scenario's
// clock offset, with prior as the output of its earlier lives, and returns
// once it is ready.
func (m *musterInstanceManager) startReplicaAgain(ctx context.Context, view *MusterInstance, prior *InstanceLogs, logger TestLogger) error {
	// The new process must outlive the step that restarted it: ctx is the
	// step's context, and a step with a timeout cancels it as soon as the
	// step returns, which would kill the process right after readiness. The
	// process ends the way the first one did, through DestroyInstance.
	proc, err := m.startMusterProcess(context.WithoutCancel(ctx), serveSpecOf(view), logger)
	if err != nil {
		m.mu.Lock()
		delete(m.processes, view.ID)
		m.mu.Unlock()
		view.Logs = prior
		return fmt.Errorf("failed to start muster instance %s again: %w", view.ID, err)
	}
	proc.logCapture.setPrior(prior)

	m.mu.Lock()
	m.processes[view.ID] = proc
	m.mu.Unlock()
	view.Process = proc.cmd.Process
	view.StartTime = time.Now()
	view.Logs = nil

	if m.debug {
		logger.Debug("🔁 muster instance %s started again (PID %d), waiting for readiness\n", view.ID, proc.cmd.Process.Pid)
	}
	if err := m.WaitForReady(ctx, view, logger); err != nil {
		return err
	}
	return verifyClockOffset(view)
}

// verifyClockOffset checks that a process started again runs at the
// scenario's offset, so time never ran backwards across the restart (a pod
// restart does not turn the wall clock back). A binary that ignores the
// offset would have run on the system time until now: refuse to carry on as
// if it had not.
func verifyClockOffset(view *MusterInstance) error {
	offset, err := clock.RemoteOffset(view.ClockSocketPath)
	if err != nil {
		return fmt.Errorf("failed to read the clock offset of the restarted instance: %w", err)
	}
	if offset != view.ClockOffset {
		return fmt.Errorf("the restarted instance's clock is %s ahead, the scenario's %s: muster serve ignores %s", offset, view.ClockOffset, clock.EnvOffset)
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
