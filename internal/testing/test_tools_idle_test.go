package testing

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeIdleEndpoint serves the clock control socket's idle verb, answering
// the nth request (from 0) with answer(n), and counts the requests.
type fakeIdleEndpoint struct {
	socket string
	mu     sync.Mutex
	asked  int
}

func newFakeIdleEndpoint(t *testing.T, answer func(n int) string) *fakeIdleEndpoint {
	t.Helper()
	e := &fakeIdleEndpoint{}
	e.socket = newTestClockSocket(t, func(line string) string {
		if line != "idle" {
			return "error: unexpected command " + line
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		n := e.asked
		e.asked++
		return answer(n)
	})
	return e
}

// newTestClockSocket serves one clock control request per connection.
func newTestClockSocket(t *testing.T, answer func(string) string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "idle")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "clock.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if line, err := bufio.NewReader(conn).ReadString('\n'); err == nil {
				_, _ = fmt.Fprintln(conn, answer(strings.TrimSpace(line)))
			}
			_ = conn.Close()
		}
	}()
	return socket
}

func (e *fakeIdleEndpoint) requests() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.asked
}

func TestWaitIdleNeedsTwoIdleAnswersInARow(t *testing.T) {
	answers := []string{"ok busy reconcile: 1 in flight", "ok idle", "ok busy capability poll: 1 in flight", "ok idle", "ok idle"}
	e := newFakeIdleEndpoint(t, func(n int) string { return answers[min(n, len(answers)-1)] })
	waited, err := waitIdle(context.Background(), map[string]string{"replica-0": e.socket}, 10*time.Second, time.Millisecond)
	require.NoError(t, err)
	require.GreaterOrEqual(t, waited, time.Duration(0))
	require.Equal(t, 5, e.requests(), "a busy answer between two idle ones starts the count again")
}

func TestWaitIdleFailsAtTheTimeoutNamingWhatWasBusy(t *testing.T) {
	e := newFakeIdleEndpoint(t, func(int) string {
		return "ok busy reconcile: 1 in flight; timer of workqueue.waitingLoop: due, not fired"
	})
	_, err := waitIdle(context.Background(), map[string]string{"replica-0": e.socket}, 20*time.Millisecond, time.Millisecond)
	require.ErrorContains(t, err, "not idle after 20ms")
	require.ErrorContains(t, err, "reconcile: 1 in flight; timer of workqueue.waitingLoop: due, not fired")
}

func TestWaitIdleStopsWithItsContext(t *testing.T) {
	e := newFakeIdleEndpoint(t, func(int) string { return "ok busy reconcile: 1 in flight" })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := waitIdle(ctx, map[string]string{"replica-0": e.socket}, time.Minute, time.Millisecond)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "reconcile: 1 in flight")
}

func TestWaitIdleWithoutAnIdleVerb(t *testing.T) {
	_, err := waitIdle(context.Background(), map[string]string{"replica-0": filepath.Join(t.TempDir(), "none.sock")}, time.Second, time.Millisecond)
	require.ErrorContains(t, err, "answers no idle verb")

	e := newFakeIdleEndpoint(t, func(int) string { return "error: unknown command \"idle\"" })
	_, err = waitIdle(context.Background(), map[string]string{"replica-0": e.socket}, time.Second, time.Millisecond)
	require.ErrorContains(t, err, "unknown command")
}

func TestDescribeBusy(t *testing.T) {
	require.Equal(t, "a; b", describeBusy([]string{"a", "b"}))
	require.Contains(t, describeBusy(nil), "nothing named")
}

// TestWaitIdleTool: the step's arguments, the no-instance guard and the
// answer.
func TestWaitIdleTool(t *testing.T) {
	ctx := context.Background()
	bare := &TestToolsHandler{logger: NewStdoutLogger(false, false)}
	_, err := bare.HandleTestTool(ctx, TestToolWaitIdle, map[string]interface{}{"timeout": "0s"})
	require.ErrorContains(t, err, "must be positive")
	_, err = bare.HandleTestTool(ctx, TestToolWaitIdle, map[string]interface{}{"timeout": "soon"})
	require.ErrorContains(t, err, "invalid timeout")
	_, err = bare.HandleTestTool(ctx, TestToolWaitIdle, map[string]interface{}{"timeout": 30})
	require.ErrorContains(t, err, "duration string")
	_, err = bare.HandleTestTool(ctx, TestToolWaitIdle, map[string]interface{}{})
	require.ErrorContains(t, err, "not available")
	require.True(t, IsTestTool(TestToolWaitIdle))

	m := newStorageTestManager(t)
	inst := &MusterInstance{ID: "inst"}
	h := NewTestToolsHandler(m, inst, true, m.logger)
	_, err = h.HandleTestTool(ctx, TestToolWaitIdle, map[string]interface{}{})
	require.ErrorContains(t, err, "no clock control socket")

	inst.ClockSocketPath = newFakeIdleEndpoint(t, func(int) string { return "ok idle" }).socket
	answer, err := h.HandleTestTool(ctx, TestToolWaitIdle, map[string]interface{}{"timeout": "10s"})
	require.NoError(t, err)
	require.Equal(t, true, answer.(map[string]interface{})["idle"])
	waited, err := time.ParseDuration(answer.(map[string]interface{})["waited"].(string))
	require.NoError(t, err)
	require.GreaterOrEqual(t, waited, idleConfirmInterval, "two idle answers are an interval apart")
}
