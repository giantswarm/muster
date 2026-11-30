package clock

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/pkg/logging"
)

const (
	// EnvControlSocket is the environment variable that selects the clock's
	// control socket. Set by the integration test harness for every instance
	// it runs; unset in production, where nothing can move the clock.
	EnvControlSocket = "MUSTER_TEST_CLOCK"
	// EnvStart freezes the controllable clock at an RFC 3339 instant: Now is
	// that instant plus the offset, and timers fire only when the clock is
	// advanced. Ignored without EnvControlSocket.
	EnvStart = "MUSTER_TEST_CLOCK_START"
	// EnvOffset starts the controllable clock advanced by a Go duration, so
	// a restarted process resumes the scenario's time from its first
	// instant. Ignored without EnvControlSocket.
	EnvOffset = "MUSTER_TEST_CLOCK_OFFSET"
)

// controlTimeout bounds one exchange on the control socket, either side.
const controlTimeout = 5 * time.Second

// config is the process clock the environment asks for.
type config struct {
	// socket is the control socket; empty in production.
	socket string
	// start freezes the clock; zero to follow the system time.
	start time.Time
	// offset is how far the clock starts advanced.
	offset time.Duration
}

// configFromEnv reads the clock's variables. EnvStart and EnvOffset count
// only together with EnvControlSocket: production can never move its clock.
func configFromEnv() (config, error) {
	cfg := config{socket: os.Getenv(EnvControlSocket)}
	if cfg.socket == "" {
		return cfg, nil
	}
	if v := os.Getenv(EnvStart); v != "" {
		start, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return config{socket: cfg.socket}, fmt.Errorf("clock: %s=%q is not an RFC 3339 instant: %w", EnvStart, v, err)
		}
		cfg.start = start
	}
	if v := os.Getenv(EnvOffset); v != "" {
		offset, err := time.ParseDuration(v)
		if err != nil || offset < 0 {
			return config{socket: cfg.socket}, fmt.Errorf("clock: %s=%q is not a non-negative Go duration", EnvOffset, v)
		}
		cfg.offset = offset
	}
	return cfg, nil
}

// StartControl serves the clock's control endpoint on the Unix socket named
// by MUSTER_TEST_CLOCK and returns the function that stops it and removes the
// socket file. With the variable unset it serves nothing and returns a no-op.
// A socket file a previous life of the process left behind is replaced. An
// invalid MUSTER_TEST_CLOCK_START or MUSTER_TEST_CLOCK_OFFSET is an error.
func StartControl() (stop func(), err error) {
	cfg, err := configFromEnv()
	if err != nil {
		return nil, err
	}
	if cfg.socket == "" {
		if os.Getenv(EnvStart) != "" || os.Getenv(EnvOffset) != "" {
			logging.Warn("Clock", "%s and %s are ignored without %s: the clock is the system time", EnvStart, EnvOffset, EnvControlSocket)
		}
		return func() {}, nil
	}
	c := process().controlled
	if c == nil {
		return nil, fmt.Errorf("clock: %s was set after the process clock was chosen", EnvControlSocket)
	}
	_ = os.Remove(cfg.socket) //nolint:gosec // G703: the path is the harness's own socket, selected by a test-only variable
	ln, err := net.Listen("unix", cfg.socket)
	if err != nil {
		return nil, fmt.Errorf("clock: listen on %s=%s: %w", EnvControlSocket, cfg.socket, err)
	}
	if c.frozen {
		logging.Info("Clock", "Controllable clock enabled on %s (%s), frozen at %s plus %s: timers fire only when it is advanced",
			cfg.socket, EnvControlSocket, c.start.Format(time.RFC3339Nano), c.Offset())
	} else {
		logging.Info("Clock", "Controllable clock enabled on %s (%s), %s ahead of the system time: timers also fire when it is advanced",
			cfg.socket, EnvControlSocket, c.Offset())
	}
	go serveControl(ln, c)
	return func() {
		_ = ln.Close()
		_ = os.Remove(cfg.socket) //nolint:gosec // G703: same socket as above
	}, nil
}

func serveControl(ln net.Listener, c *controllable) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleControl(conn, c)
	}
}

// handleControl answers one request line on conn and closes it.
func handleControl(conn net.Conn, c *controllable) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(controlTimeout))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(conn, c.respond(strings.TrimSpace(line)))
}

// idleReply and busyPrefix are the idle verb's two answers after "ok ".
const (
	idleReply  = "idle"
	busyPrefix = "busy "
	busySep    = "; "
)

// respond executes one control line:
//   - "advance <duration>" moves the clock and answers "ok <total offset>";
//   - "offset" answers "ok <total offset>";
//   - "idle" answers "ok idle", or "ok busy <what>; <what>..." naming the
//     tracked work, callbacks and timers that keep the process busy;
//   - anything else answers "error: ...".
func (c *controllable) respond(line string) string {
	verb, arg, _ := strings.Cut(line, " ")
	switch verb {
	case "offset":
		return "ok " + c.Offset().String()
	case "idle":
		if busy := c.busy(); len(busy) > 0 {
			return "ok " + busyPrefix + strings.Join(busy, busySep)
		}
		return "ok " + idleReply
	case "advance":
		d, err := time.ParseDuration(strings.TrimSpace(arg))
		if err != nil {
			return "error: invalid duration " + strconv.Quote(strings.TrimSpace(arg))
		}
		total, err := c.Advance(d)
		if err != nil {
			return "error: " + err.Error()
		}
		logging.Debug("Clock", "Clock advanced by %s, offset now %s", d, total)
		return "ok " + total.String()
	}
	return "error: unknown command " + strconv.Quote(verb)
}

// RemoteAdvance makes one jump of d on the process serving path and returns
// its total offset. Every due timer fires once at the landing instant.
func RemoteAdvance(path string, d time.Duration) (time.Duration, error) {
	return requestDuration(path, "advance "+d.String())
}

// RemoteOffset returns the total offset of the process serving its control
// endpoint on path.
func RemoteOffset(path string) (time.Duration, error) {
	return requestDuration(path, "offset")
}

// RemoteIdle asks the process serving its control endpoint on path whether it
// is idle. It returns nil when it is, else what keeps it busy.
func RemoteIdle(path string) (busy []string, err error) {
	reply, err := request(path, "idle")
	if err != nil {
		return nil, err
	}
	if reply == idleReply {
		return nil, nil
	}
	if what, ok := strings.CutPrefix(reply, busyPrefix); ok {
		return strings.Split(what, busySep), nil
	}
	return nil, fmt.Errorf("clock control %s: unexpected idle answer %q", path, reply)
}

func requestDuration(path, line string) (time.Duration, error) {
	reply, err := request(path, line)
	if err != nil {
		return 0, err
	}
	return time.ParseDuration(reply)
}

// request sends one line to the control endpoint on path and returns the
// answer after its "ok ".
func request(path, line string) (string, error) {
	conn, err := net.DialTimeout("unix", path, controlTimeout)
	if err != nil {
		return "", fmt.Errorf("clock control %s: %w", path, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(controlTimeout))
	if _, err := fmt.Fprintln(conn, line); err != nil {
		return "", fmt.Errorf("clock control %s: %w", path, err)
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("clock control %s: %w", path, err)
	}
	reply = strings.TrimSpace(reply)
	if answer, ok := strings.CutPrefix(reply, "ok "); ok {
		return answer, nil
	}
	return "", fmt.Errorf("clock control %s: %s", path, reply)
}
