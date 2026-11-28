package testing

import (
	"os"
	"sync"
	"testing"
	"time"
)

// The package's k8senv tests share one control plane: k8senv's manager is a
// process-wide singleton that cannot start again once it has shut down, so a
// second test starting its own would fail. TestMain stops it after the run.
var (
	sharedControlPlaneOnce sync.Once
	sharedControlPlane     = &controlPlane{}
	sharedControlPlaneDir  string
)

// newK8senvTestManager returns a manager on the package's shared control
// plane, started on first use in a directory of its own (the managers'
// temporary directories go with each test).
func newK8senvTestManager(t *testing.T) *musterInstanceManager {
	t.Helper()
	mgr, err := NewMusterInstanceManagerWithConfig(false, 39000, NewStdoutLogger(false, false), false, time.Second)
	if err != nil {
		t.Fatalf("NewMusterInstanceManagerWithConfig: %v", err)
	}
	m := mgr.(*musterInstanceManager)
	sharedControlPlaneOnce.Do(func() {
		dir, err := os.MkdirTemp("", "muster-k8senv-tests")
		if err != nil {
			t.Fatalf("control plane directory: %v", err)
		}
		sharedControlPlaneDir = dir
	})
	m.controlPlane = sharedControlPlane
	if err := m.controlPlane.start(m.logger, false, sharedControlPlaneDir); err != nil {
		t.Fatalf("shared control plane: %v", err)
	}
	t.Cleanup(func() {
		m.controlPlane = &controlPlane{}
		_ = m.Cleanup()
	})
	return m
}

// stopSharedControlPlane ends the package's control plane, if a test started
// it.
func stopSharedControlPlane() {
	_ = sharedControlPlane.stop()
	if sharedControlPlaneDir != "" {
		_ = os.RemoveAll(sharedControlPlaneDir)
	}
}
