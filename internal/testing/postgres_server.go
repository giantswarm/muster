package testing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The environment of the run's Postgres server.
const (
	// PostgresDSNEnv names an admin DSN of a running Postgres server the run
	// gives its scenarios their databases on; muster test --postgres-dsn
	// takes precedence over it.
	PostgresDSNEnv = "MUSTER_TEST_POSTGRES_DSN"
	// PostgresBinEnv names the directory of the initdb and postgres the
	// harness starts a server with when no DSN is given; PATH otherwise.
	PostgresBinEnv = "MUSTER_TEST_POSTGRES_BIN"
	// musterPostgresDSNEnv is the DSN muster serve's runtime connects with:
	// the scenario's runtime role, which owns nothing.
	musterPostgresDSNEnv = "MUSTER_POSTGRES_DSN"
	// musterPostgresMigrateDSNEnv is the DSN muster serve's migrations run
	// with: the role that owns the scenario's database.
	musterPostgresMigrateDSNEnv = "MUSTER_POSTGRES_MIGRATE_DSN"
)

// postgresStartTimeout bounds the server's first start: an initdb and a
// postgres start on a loaded machine, or a CI service container that is still
// initialising when the first scenario asks for it.
const postgresStartTimeout = 2 * time.Minute

// postgresMinVersion is the oldest server the harness supports: DROP DATABASE
// ... WITH (FORCE), which ends a scenario's connections, is Postgres 13.
const postgresMinVersion = 130000

// postgresServer is the one Postgres server a muster test run shares between
// the instances with pre_configuration.postgres: a running server named by an
// admin DSN, or one the harness starts on first use. Each instance gets a
// database and a login role of its own on it (see startPostgres) and reaches
// it through a relay of its own; the server itself is never touched by a
// scenario.
type postgresServer struct {
	// dsn is the admin DSN of a running server; empty when the harness starts
	// one.
	dsn string

	once     sync.Once
	startErr error
	// admin is the superuser's connection configuration, on the server's
	// maintenance database.
	admin *pgx.ConnConfig
	// local is the server the harness started, nil for a running one;
	// localPort is the allocator port it listens on.
	local     *localPostgres
	localPort int

	// instances holds what each instance owns on the server, by instance ID.
	mu        sync.Mutex
	instances map[string]*instancePostgres
}

// newPostgresServer returns the run's Postgres server, not started; dsn is
// the admin DSN of a running server, or empty.
func newPostgresServer(dsn string) *postgresServer {
	return &postgresServer{dsn: dsn, instances: make(map[string]*instancePostgres)}
}

// unavailableReason reports why the run has no Postgres, or "" when it has
// one: a DSN, or the binaries to start a server with as a user Postgres runs
// as. A server that is named but unreachable is not unavailable: that fails
// the scenario that needs it.
func (s *postgresServer) unavailableReason() string {
	if s.dsn != "" {
		return ""
	}
	_, reason := localPostgresBinaries(os.Geteuid())
	return reason
}

// start brings the server up once -- connects to the named one, or starts
// one under dir on a port allocPort reserves -- and checks it can host the
// scenarios' databases; later calls report the first result.
func (s *postgresServer) start(dir string, allocPort func() (int, error), logger TestLogger, debug bool) error {
	s.once.Do(func() {
		s.startErr = s.startOnce(dir, allocPort, logger, debug)
	})
	return s.startErr
}

func (s *postgresServer) startOnce(dir string, allocPort func() (int, error), logger TestLogger, debug bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), postgresStartTimeout)
	defer cancel()

	if s.dsn != "" {
		cfg, err := parseAdminDSN(s.dsn)
		if err != nil {
			return err
		}
		s.admin = cfg
		if err := waitForPostgres(ctx, cfg, nil); err != nil {
			return fmt.Errorf("the Postgres server of %s: %w", PostgresDSNEnv, err)
		}
		if debug {
			logger.Debug("🐘 Using the Postgres server at %s\n", s.targetAddr())
		}
		return nil
	}

	bins, reason := localPostgresBinaries(os.Geteuid())
	if reason != "" {
		return errors.New(reason)
	}
	port, err := allocPort()
	if err != nil {
		return fmt.Errorf("failed to find available port for the Postgres server: %w", err)
	}
	s.localPort = port
	local, cfg, err := startLocalPostgres(ctx, bins, dir, port)
	if err != nil {
		return err
	}
	s.local, s.admin = local, cfg
	if err := waitForPostgres(ctx, cfg, local.done); err != nil {
		return fmt.Errorf("the Postgres server the harness started: %w%s", err, local.logTail())
	}
	if debug {
		logger.Debug("🐘 Started Postgres (PID %d, %s) at %s with its data in %s\n", local.pid(), bins.postgres, s.targetAddr(), local.dir)
	}
	return nil
}

// parseAdminDSN parses an admin DSN and checks it names a server the relays
// can dial.
func parseAdminDSN(dsn string) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid Postgres admin DSN: %w", err)
	}
	if strings.HasPrefix(cfg.Host, "/") {
		return nil, fmt.Errorf("the Postgres admin DSN names the Unix socket directory %s: name its TCP host and port, which the per-scenario relays dial", cfg.Host)
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	return cfg, nil
}

// waitForPostgres connects until the server accepts the admin, then checks the
// admin is a superuser of a server new enough. A refused connection and a
// server still starting up are retried until ctx ends, or exited closes (the
// server the harness started died); any other answer of the server fails at
// once: a wrong password does not get better by waiting.
func waitForPostgres(ctx context.Context, cfg *pgx.ConnConfig, exited <-chan struct{}) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err == nil {
			err = checkPostgresAdmin(ctx, conn)
			_ = conn.Close(context.WithoutCancel(ctx))
			return err
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code != "57P03" { // cannot_connect_now: starting up
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("not accepting connections after %s: %w", postgresStartTimeout, err)
		case <-exited:
			return fmt.Errorf("postgres exited before it accepted connections: %w", err)
		case <-ticker.C:
		}
	}
}

// checkPostgresAdmin checks that the connection's role may create the roles
// and databases of the scenarios, on a server that can drop them again.
func checkPostgresAdmin(ctx context.Context, conn *pgx.Conn) error {
	var version int
	var superuser bool
	err := conn.QueryRow(ctx, "SELECT current_setting('server_version_num')::int, rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&version, &superuser)
	if err != nil {
		return fmt.Errorf("failed to read the server version and the admin's role: %w", err)
	}
	if version < postgresMinVersion {
		return fmt.Errorf("server version %d is older than Postgres 13, the oldest the harness supports", version)
	}
	if !superuser {
		return fmt.Errorf("the admin role %s is not a superuser: it creates a role and a database for every scenario", conn.Config().User)
	}
	return nil
}

// stop stops the server the harness started, by its PID, and releases its
// port; a running server named by a DSN is left as it is.
func (s *postgresServer) stop(release func(port int)) error {
	if s.local == nil {
		return nil
	}
	err := s.local.stop()
	s.local = nil
	release(s.localPort)
	return err
}

// targetAddr is the host:port the instances' relays dial.
func (s *postgresServer) targetAddr() string {
	return net.JoinHostPort(s.admin.Host, strconv.Itoa(int(s.admin.Port)))
}

// connConfig is the configuration of a connection straight to the server
// (not through a relay) on database, as the admin or, with a login's name,
// as that role.
func (s *postgresServer) connConfig(database string, login postgresLogin) *pgx.ConnConfig {
	cfg := s.admin.Copy()
	cfg.Database = database
	if login.name != "" {
		cfg.User, cfg.Password = login.name, login.password
	}
	return cfg
}

// relayDSN is a DSN muster serve gets: login on database, through the
// instance's relay at relayAddr, with the admin DSN's choice of TLS (the
// relay passes TLS through; no host name to verify is left).
func (s *postgresServer) relayDSN(relayAddr, database string, login postgresLogin) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(login.name, login.password),
		Host:     relayAddr,
		Path:     "/" + database,
		RawQuery: url.Values{"sslmode": {s.sslMode()}}.Encode(),
	}
	return u.String()
}

// sslMode is the sslmode the admin DSN amounts to, without verification.
func (s *postgresServer) sslMode() string {
	if s.admin.TLSConfig == nil {
		return "disable"
	}
	for _, fallback := range s.admin.Fallbacks {
		if fallback.TLSConfig == nil {
			return "prefer"
		}
	}
	return "require"
}

// randomHex returns n random bytes, hex-encoded: a password with no
// character that needs quoting.
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate a password: %w", err)
	}
	return hex.EncodeToString(b), nil
}
