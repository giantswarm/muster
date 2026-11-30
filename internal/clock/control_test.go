package clock

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// shortTempDir returns a temporary directory short enough for a Unix socket
// path (t.TempDir can exceed the limit under a long test name).
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "clk")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// clearClockEnv unsets the clock's variables for the test.
func clearClockEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{EnvControlSocket, EnvStart, EnvOffset} {
		t.Setenv(name, "")
	}
}

// TestConfigFromEnv: the start and offset count only with the control
// socket, so production can never move its clock.
func TestConfigFromEnv(t *testing.T) {
	clearClockEnv(t)
	t.Setenv(EnvStart, "2026-11-23T09:00:00Z")
	t.Setenv(EnvOffset, "5m")
	cfg, err := configFromEnv()
	require.NoError(t, err)
	require.Equal(t, config{}, cfg, "without the socket the start and the offset are ignored")
	require.Nil(t, newProcessClock(cfg).controlled)

	t.Setenv(EnvControlSocket, "/tmp/x/clock.sock")
	cfg, err = configFromEnv()
	require.NoError(t, err)
	require.Equal(t, config{socket: "/tmp/x/clock.sock", start: testStart, offset: 5 * time.Minute}, cfg)
	frozen := newProcessClock(cfg).controlled
	require.NotNil(t, frozen)
	require.Equal(t, testStart.Add(5*time.Minute), frozen.Now(), "a frozen process starts at the start plus the offset")

	t.Setenv(EnvStart, "")
	cfg, err = configFromEnv()
	require.NoError(t, err)
	following := newProcessClock(cfg).controlled
	require.Equal(t, 5*time.Minute, following.Offset())
	require.WithinDuration(t, time.Now().Add(5*time.Minute), following.Now(), 50*time.Millisecond)

	t.Setenv(EnvStart, "Monday")
	_, err = configFromEnv()
	require.ErrorContains(t, err, EnvStart)
	t.Setenv(EnvStart, "")
	t.Setenv(EnvOffset, "-1m")
	_, err = configFromEnv()
	require.ErrorContains(t, err, EnvOffset)
	t.Setenv(EnvOffset, "soon")
	_, err = configFromEnv()
	require.ErrorContains(t, err, EnvOffset)
}

func TestStartControlWithoutTheVariableIsANoop(t *testing.T) {
	clearClockEnv(t)
	t.Setenv(EnvStart, "2026-11-23T09:00:00Z") // ignored, with a warning
	stop, err := StartControl()
	require.NoError(t, err)
	stop()
}

func TestStartControlRefusesAnInvalidStart(t *testing.T) {
	clearClockEnv(t)
	t.Setenv(EnvControlSocket, filepath.Join(shortTempDir(t), "clock.sock"))
	t.Setenv(EnvStart, "yesterday")
	_, err := StartControl()
	require.ErrorContains(t, err, EnvStart)
}

func TestStartControlRefusesAProcessClockOnTheSystemTime(t *testing.T) {
	clearClockEnv(t)
	useSystemTimeForTest(t)
	t.Setenv(EnvControlSocket, filepath.Join(shortTempDir(t), "clock.sock"))
	_, err := StartControl()
	require.ErrorContains(t, err, "after the process clock was chosen")
}

// TestControlSocketAdvancesTheClock: the endpoint the variable selects
// answers advance, offset and idle requests and refuses the rest; the socket
// file is removed when the control stops.
func TestControlSocketAdvancesTheClock(t *testing.T) {
	clearClockEnv(t)
	c := useForTest(t, newControllable(testStart, 0))
	sock := filepath.Join(shortTempDir(t), "clock.sock")
	t.Setenv(EnvControlSocket, sock)
	stop, err := StartControl()
	require.NoError(t, err)

	offsetBefore, err := RemoteOffset(sock)
	require.NoError(t, err)
	require.Zero(t, offsetBefore)

	total, err := RemoteAdvance(sock, 2*time.Minute)
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, total)
	require.Equal(t, testStart.Add(2*time.Minute), c.Now())

	total, err = RemoteAdvance(sock, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute+30*time.Second, total)

	_, err = RemoteAdvance(sock, -time.Second)
	require.ErrorContains(t, err, "cannot move backwards")

	busy, err := RemoteIdle(sock)
	require.NoError(t, err)
	require.Empty(t, busy)
	done := Track("reconcile")
	poll := Track("capability poll")
	busy, err = RemoteIdle(sock)
	require.NoError(t, err)
	require.Equal(t, []string{"capability poll: 1 in flight", "reconcile: 1 in flight"}, busy)
	done()
	poll()

	_, err = request(sock, "rewind 5m")
	require.ErrorContains(t, err, "unknown command")
	_, err = request(sock, "advance soon")
	require.ErrorContains(t, err, "invalid duration")

	stop()
	_, statErr := os.Stat(sock)
	require.True(t, os.IsNotExist(statErr), "the socket file must be removed when the control stops")
	_, err = RemoteOffset(sock)
	require.Error(t, err, "nothing serves the socket after stop")
	_, err = RemoteIdle(sock)
	require.Error(t, err)
}

func TestStartControlReplacesAStaleSocketFile(t *testing.T) {
	clearClockEnv(t)
	useForTest(t, newControllable(time.Time{}, 0))
	sock := filepath.Join(shortTempDir(t), "clock.sock")
	require.NoError(t, os.WriteFile(sock, nil, 0o600))
	t.Setenv(EnvControlSocket, sock)
	stop, err := StartControl()
	require.NoError(t, err)
	defer stop()
	_, err = RemoteOffset(sock)
	require.NoError(t, err)
}

func TestStartControlFailsOnAnUnusablePath(t *testing.T) {
	clearClockEnv(t)
	useForTest(t, newControllable(time.Time{}, 0))
	t.Setenv(EnvControlSocket, filepath.Join(shortTempDir(t), "missing-dir", "clock.sock"))
	_, err := StartControl()
	require.ErrorContains(t, err, EnvControlSocket)
}

func TestRespond(t *testing.T) {
	c := newControllable(testStart, 0)
	require.Equal(t, "ok 0s", c.respond("offset"))
	require.Equal(t, "ok 1m0s", c.respond("advance 1m"))
	require.Equal(t, "ok 1m0s", c.respond("offset"))
	require.Equal(t, "ok idle", c.respond("idle"))
	done := c.track("reconcile")
	require.Equal(t, "ok busy reconcile: 1 in flight", c.respond("idle"))
	done()
	require.True(t, strings.HasPrefix(c.respond("advance"), "error: invalid duration"))
	require.True(t, strings.HasPrefix(c.respond(""), "error: unknown command"))
}

// TestRemoteIdleRefusesAnUnexpectedAnswer: an endpoint that answers idle
// with something else -- a process of another protocol -- is an error, not
// idle.
func TestRemoteIdleRefusesAnUnexpectedAnswer(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "clock.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = bufio.NewReader(conn).ReadString('\n')
			_, _ = fmt.Fprintln(conn, "ok sleeping")
			_ = conn.Close()
		}
	}()
	_, err = RemoteIdle(sock)
	require.ErrorContains(t, err, "unexpected idle answer")
	_, err = RemoteOffset(sock)
	require.Error(t, err, "an answer that is no duration is an error")
}
