package testing

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// noPostgresReason is why a scenario with pre_configuration.postgres is
// skipped in a run without Postgres, and how to give it one.
const noPostgresReason = "no Postgres for this run: name a running server with --postgres-dsn or " + PostgresDSNEnv +
	", or put initdb and postgres on PATH (or their directory in " + PostgresBinEnv + ")"

// postgresSuperuser is the superuser initdb creates on the harness's server.
const postgresSuperuser = "postgres"

// postgresStopTimeout bounds a fast shutdown of the harness's server before
// it is killed.
const postgresStopTimeout = 30 * time.Second

// postgresServerSettings tune the harness's server for a test run: small
// (shared_buffers, max_connections), and without durability it never needs
// (fsync, synchronous_commit, full_page_writes): its data lives as long as
// the run.
var postgresServerSettings = []string{
	"listen_addresses=127.0.0.1",
	"shared_buffers=16MB",
	"max_connections=50",
	"fsync=off",
	"synchronous_commit=off",
	"full_page_writes=off",
}

// maxUnixSocketPath is the longest Unix socket path the harness gives the
// server: sockaddr_un holds 104 bytes on macOS and 108 on Linux.
const maxUnixSocketPath = 100

// postgresBinaries are the programs the harness starts a server with.
type postgresBinaries struct {
	initdb   string
	postgres string
}

// localPostgresBinaries finds initdb and postgres for a harness running as
// euid, or says why the harness cannot start a server.
func localPostgresBinaries(euid int) (postgresBinaries, string) {
	if runtime.GOOS == "windows" {
		return postgresBinaries{}, noPostgresReason + "; the harness starts a server only on Unix, so on Windows name a running one"
	}
	// Postgres refuses to start as root; CI containers often run as root.
	if euid == 0 {
		return postgresBinaries{}, "no Postgres for this run: Postgres refuses to run as root and muster test runs as root; name a running server with --postgres-dsn or " + PostgresDSNEnv
	}
	if dir := os.Getenv(PostgresBinEnv); dir != "" {
		bins := postgresBinaries{initdb: filepath.Join(dir, "initdb"), postgres: filepath.Join(dir, "postgres")}
		for _, path := range []string{bins.initdb, bins.postgres} {
			if info, err := os.Stat(path); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
				return postgresBinaries{}, fmt.Sprintf("no Postgres for this run: %s=%s has no executable %s", PostgresBinEnv, dir, filepath.Base(path))
			}
		}
		return bins, ""
	}
	initdb, errInitdb := exec.LookPath("initdb")
	postgres, errPostgres := exec.LookPath("postgres")
	if errInitdb != nil || errPostgres != nil {
		return postgresBinaries{}, noPostgresReason
	}
	return postgresBinaries{initdb: initdb, postgres: postgres}, ""
}

// localPostgres is a postgres server process the harness started: its data,
// socket and log under dir, its process stopped by its PID at the end of the
// run.
type localPostgres struct {
	dir     string
	logPath string
	cmd     *exec.Cmd
	// done is closed when the process has exited; waitErr is its result.
	done    chan struct{}
	waitErr error
}

// startLocalPostgres initialises a cluster under dir and starts postgres on
// 127.0.0.1:port and a Unix socket in dir, with a random superuser password.
// It returns once the process runs; waitForPostgres tells when it accepts
// connections. The returned configuration is the superuser's.
func startLocalPostgres(ctx context.Context, bins postgresBinaries, dir string, port int) (*localPostgres, *pgx.ConnConfig, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("failed to create the Postgres directory: %w", err)
	}
	password, err := randomHex(16)
	if err != nil {
		return nil, nil, err
	}
	local := &localPostgres{dir: dir, logPath: filepath.Join(dir, "postgres.log"), done: make(chan struct{})}
	logFile, err := os.OpenFile(local.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create the Postgres log: %w", err)
	}

	dataDir := filepath.Join(dir, "data")
	pwFile := filepath.Join(dir, "superuser-password")
	if err := os.WriteFile(pwFile, []byte(password+"\n"), 0o600); err != nil {
		_ = logFile.Close()
		return nil, nil, fmt.Errorf("failed to write the superuser password: %w", err)
	}
	// Scenarios log in with passwords over TCP; the Unix socket, in the
	// harness's own directory, trusts whoever can reach it.
	initdb := exec.CommandContext(ctx, bins.initdb, "-D", dataDir, "-U", postgresSuperuser, "--pwfile", pwFile, //nolint:gosec // the harness's own binary and paths
		"--auth-local=trust", "--auth-host=scram-sha-256", "--encoding=UTF8", "--locale=C", "--no-sync")
	initdb.Stdout, initdb.Stderr = logFile, logFile
	err = initdb.Run()
	_ = os.Remove(pwFile)
	if err != nil {
		_ = logFile.Close()
		return nil, nil, fmt.Errorf("initdb failed: %w%s", err, local.logTail())
	}

	socketDir := dir
	if len(filepath.Join(dir, ".s.PGSQL."+strconv.Itoa(port))) > maxUnixSocketPath {
		socketDir = "" // no socket: the path does not fit; TCP is all the harness needs
	}
	args := []string{"-D", dataDir, "-p", strconv.Itoa(port), "-k", socketDir}
	for _, setting := range postgresServerSettings {
		args = append(args, "-c", setting)
	}
	cmd := exec.Command(bins.postgres, args...) //nolint:gosec // the harness's own binary and paths
	cmd.Stdout, cmd.Stderr = logFile, logFile
	// Its own process group: a Ctrl-C of the run reaches the harness, which
	// stops the server after the instances that use it.
	configureProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, nil, fmt.Errorf("failed to start postgres: %w", err)
	}
	local.cmd = cmd
	go func() {
		local.waitErr = cmd.Wait()
		_ = logFile.Close()
		close(local.done)
	}()

	cfg, err := pgx.ParseConfig(fmt.Sprintf("host=127.0.0.1 port=%d user=%s password=%s dbname=postgres sslmode=disable connect_timeout=10", port, postgresSuperuser, password))
	if err != nil {
		_ = local.stop()
		return nil, nil, fmt.Errorf("failed to configure the superuser's connection: %w", err)
	}
	return local, cfg, nil
}

// pid is the postgres process's PID.
func (l *localPostgres) pid() int {
	return l.cmd.Process.Pid
}

// stop asks postgres for a fast shutdown by its PID (SIGINT: sessions are
// ended, the server stops at once) and kills it when it has not stopped
// within postgresStopTimeout.
func (l *localPostgres) stop() error {
	select {
	case <-l.done:
		return nil
	default:
	}
	if err := l.cmd.Process.Signal(os.Interrupt); err != nil {
		_ = l.cmd.Process.Kill()
	}
	timer := time.NewTimer(postgresStopTimeout)
	defer timer.Stop()
	select {
	case <-l.done:
		return nil
	case <-timer.C:
	}
	_ = l.cmd.Process.Kill()
	<-l.done
	return fmt.Errorf("postgres (PID %d) did not stop within %s of SIGINT and was killed", l.pid(), postgresStopTimeout)
}

// logTail is the end of the server's log, for an error message.
func (l *localPostgres) logTail() string {
	data, err := os.ReadFile(l.logPath)
	if err != nil || len(data) == 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return "\n--- end of " + l.logPath + " ---\n" + strings.Join(lines, "\n")
}
