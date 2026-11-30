//go:build !windows

package testing

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCrashKillsTheProcessGroup: a crash SIGKILLs the process group -- the
// shell does not get to wait for its child -- and returns once the process
// is reaped.
func TestCrashKillsTheProcessGroup(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 300 & wait")
	configureProcAttr(cmd)
	require.NoError(t, cmd.Start())
	proc := &managedProcess{cmd: cmd, exited: make(chan struct{})}
	go func() {
		proc.waitErr = cmd.Wait()
		close(proc.exited)
	}()

	m := &musterInstanceManager{logger: NewSilentLogger(false, false)}
	require.NoError(t, m.crash(proc, "crash-test", m.logger))
	var exitErr *exec.ExitError
	require.ErrorAs(t, proc.waitErr, &exitErr)
	assert.Equal(t, "signal: killed", exitErr.Error(), "SIGKILL, not a graceful stop")
}

func TestCrashNeedsAProcess(t *testing.T) {
	m := &musterInstanceManager{logger: NewSilentLogger(false, false)}
	require.ErrorContains(t, m.crash(&managedProcess{}, "none", m.logger), "no process to kill")
}
