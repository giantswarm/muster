package testing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// postgresEnvFile is the file in an instance's directory that holds muster
// serve's Postgres environment, one VARIABLE=value per line;
// startMusterProcess reads it on every start, so a restarted process gets the
// same database.
const postgresEnvFile = "postgres.env"

// postgresServerPortOwner is the allocator owner of the harness's Postgres
// server's port, reserved for the whole run.
const postgresServerPortOwner = "postgres-server"

// Roles test_query_postgres runs a statement as.
const (
	// postgresRoleAdmin is the server's superuser, the default.
	postgresRoleAdmin = "admin"
	// postgresRoleMuster is the role muster's runtime connects with
	// (MUSTER_POSTGRES_DSN): it owns nothing and may do what the migrations
	// grant it.
	postgresRoleMuster = "muster"
	// postgresRoleOwner is the role that owns the scenario's database, which
	// muster's migrations run as (MUSTER_POSTGRES_MIGRATE_DSN).
	postgresRoleOwner = "owner"
)

// postgresLogin is a login role and its password.
type postgresLogin struct {
	name     string
	password string
}

// instancePostgres is what an instance owns on the run's Postgres server: a
// database, the role that owns it (muster's migrations), the role muster's
// runtime connects with, and the relay between muster and the server that
// both of muster's DSNs point at.
type instancePostgres struct {
	database  string
	owner     postgresLogin
	runtime   postgresLogin
	relay     *tcpRelay
	relayPort int
}

// postgresNames are the database and the two roles of an instance: its ID as
// a Postgres identifier, cut to fit and made unique again by a hash of the
// ID, so no two instances share a name on a shared server.
func postgresNames(instanceID string) (database, owner, runtime string) {
	var b strings.Builder
	for _, r := range strings.ToLower(instanceID) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	sum := sha256.Sum256([]byte(instanceID))
	// 63 bytes is Postgres's identifier limit: mt_<base>_<hash>_muster.
	const maxBase = 63 - len("mt_") - len("_") - 8 - len("_muster")
	base := strings.Trim(b.String(), "_")
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "_")
	}
	database = "mt_" + base + "_" + hex.EncodeToString(sum[:])[:8]
	return database, database + "_owner", database + "_muster"
}

// newPostgresLogin is the login role name with a random password.
func newPostgresLogin(name string) (postgresLogin, error) {
	password, err := randomHex(16)
	return postgresLogin{name: name, password: password}, err
}

// startPostgres gives an instance with pre_configuration.postgres its
// database: the run's server (started on first use), the owner and runtime
// roles and the database the owner owns, a relay on a port from the
// harness's allocator, and muster's two DSNs through that relay, written
// where startMusterProcess reads them. The database outlives
// test_restart_instance; stopPostgres drops it.
func (m *musterInstanceManager) startPostgres(ctx context.Context, instanceID, configPath string, config *MusterPreConfiguration, logger TestLogger) error {
	if config == nil || !config.Postgres {
		return nil
	}
	allocPort := func() (int, error) {
		port, err := m.findAvailablePort(postgresServerPortOwner, logger)
		if err == nil {
			m.closeReservedListener(port) // postgres binds it itself
		}
		return port, err
	}
	if err := m.postgres.start(m.tempDir, allocPort, logger, m.debug); err != nil {
		return fmt.Errorf("pre_configuration.postgres: %w", err)
	}

	database, ownerName, runtimeName := postgresNames(instanceID)
	owner, err := newPostgresLogin(ownerName)
	if err != nil {
		return err
	}
	runtime, err := newPostgresLogin(runtimeName)
	if err != nil {
		return err
	}
	relay, port, err := m.newInstanceRelay(instanceID, "postgres relay", m.postgres.targetAddr(), 0, logger)
	if err != nil {
		return err
	}
	ip := &instancePostgres{database: database, owner: owner, runtime: runtime, relay: relay, relayPort: port}
	m.postgres.mu.Lock()
	m.postgres.instances[instanceID] = ip
	m.postgres.mu.Unlock()

	fail := func(err error) error {
		m.stopPostgres(instanceID, logger)
		return err
	}
	if err := m.postgres.createDatabase(ctx, ip); err != nil {
		return fail(err)
	}
	if err := relay.open(); err != nil {
		return fail(err)
	}
	env := musterPostgresDSNEnv + "=" + m.postgres.relayDSN(relay.addr(), database, runtime) + "\n" +
		musterPostgresMigrateDSNEnv + "=" + m.postgres.relayDSN(relay.addr(), database, owner) + "\n"
	if err := os.WriteFile(filepath.Join(configPath, postgresEnvFile), []byte(env), 0o600); err != nil {
		return fail(fmt.Errorf("failed to write the Postgres DSNs: %w", err))
	}
	if m.debug {
		logger.Debug("🐘 Instance %s has database %s (owner %s, runtime role %s) via %s\n", instanceID, database, owner.name, runtime.name, relay.addr())
	}
	return nil
}

// createDatabase creates the instance's roles and its database: owned, with
// its public schema, by the owner role; open to the runtime role, which owns
// nothing and may create nothing; closed to every other role. Migrations,
// running as the owner, grant the runtime role what it may do.
func (s *postgresServer) createDatabase(ctx context.Context, ip *instancePostgres) error {
	db := pgx.Identifier{ip.database}.Sanitize()
	owner, runtime := pgx.Identifier{ip.owner.name}.Sanitize(), pgx.Identifier{ip.runtime.name}.Sanitize()
	// The passwords are hex: nothing to quote.
	if err := s.exec(ctx, s.admin,
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", owner, ip.owner.password),
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", runtime, ip.runtime.password),
		fmt.Sprintf("CREATE DATABASE %s OWNER %s", db, owner),
		fmt.Sprintf("REVOKE ALL ON DATABASE %s FROM PUBLIC", db),
		fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s", db, runtime),
	); err != nil {
		return fmt.Errorf("failed to create database %s: %w", ip.database, err)
	}
	// Before Postgres 15 everyone may create in public, which the bootstrap
	// superuser owns; from 15 on this is what a new database looks like.
	if err := s.exec(ctx, s.connConfig(ip.database, postgresLogin{}),
		fmt.Sprintf("ALTER SCHEMA public OWNER TO %s", owner),
		"REVOKE CREATE ON SCHEMA public FROM PUBLIC",
	); err != nil {
		return fmt.Errorf("failed to hand the public schema of %s to its owner: %w", ip.database, err)
	}
	return nil
}

// stopPostgres releases what the instance held on the server: the relay and
// its port, then the database (its connections ended) and both roles.
func (m *musterInstanceManager) stopPostgres(instanceID string, logger TestLogger) {
	m.postgres.mu.Lock()
	ip, exists := m.postgres.instances[instanceID]
	delete(m.postgres.instances, instanceID)
	m.postgres.mu.Unlock()
	if !exists {
		return
	}
	ip.relay.shutdown()
	m.releasePort(ip.relayPort, instanceID, logger)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.postgres.dropDatabase(ctx, ip.database, ip.runtime.name, ip.owner.name); err != nil {
		logger.Info("⚠️  %v\n", err)
		return
	}
	if m.debug {
		logger.Debug("🐘 Dropped database %s and roles %s, %s of %s\n", ip.database, ip.owner.name, ip.runtime.name, instanceID)
	}
}

// dropDatabase drops the database, ending its connections, then ends the
// roles' other sessions and drops the roles.
func (s *postgresServer) dropDatabase(ctx context.Context, database string, roles ...string) error {
	statements := []string{fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", pgx.Identifier{database}.Sanitize())}
	for _, role := range roles {
		statements = append(statements,
			// A name postgresNames made: nothing to quote.
			fmt.Sprintf("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '%s'", role),
			fmt.Sprintf("DROP ROLE IF EXISTS %s", pgx.Identifier{role}.Sanitize()))
	}
	if err := s.exec(ctx, s.admin, statements...); err != nil {
		return fmt.Errorf("failed to drop database %s and its roles: %w", database, err)
	}
	return nil
}

// exec runs statements one by one on a connection with cfg.
func (s *postgresServer) exec(ctx context.Context, cfg *pgx.ConnConfig, statements ...string) error {
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("failed to connect to Postgres as %s: %w", cfg.User, err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	for _, statement := range statements {
		if _, err := conn.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// postgresFor returns what the instance owns on the Postgres server, or the
// error a scenario without pre_configuration.postgres gets from a Postgres
// tool.
func (m *musterInstanceManager) postgresFor(instanceID string) (*instancePostgres, error) {
	m.postgres.mu.Lock()
	defer m.postgres.mu.Unlock()
	ip := m.postgres.instances[instanceID]
	if ip == nil {
		return nil, fmt.Errorf("instance %s has no database; declare pre_configuration.postgres: true", instanceID)
	}
	return ip, nil
}

// SetPostgresReachable closes or opens the relay between the instance and the
// Postgres server, and returns its address: closed, every connection muster
// holds (runtime and migrations alike) breaks and its next connect is
// refused; open again, it connects. The server and the other instances'
// databases are untouched.
func (m *musterInstanceManager) SetPostgresReachable(instanceID string, reachable bool) (string, error) {
	ip, err := m.postgresFor(instanceID)
	if err != nil {
		return "", err
	}
	if !reachable {
		ip.relay.close()
		return ip.relay.addr(), nil
	}
	return ip.relay.addr(), ip.relay.open()
}

// QueryPostgres runs sql with params in the instance's database, straight on
// the server (so it works while the relay is closed), as the superuser (role
// admin or ""), as the role muster's runtime connects with (role muster) or
// as the database's owner (role owner).
func (m *musterInstanceManager) QueryPostgres(ctx context.Context, instanceID, role, sql string, params []interface{}) (map[string]interface{}, error) {
	ip, err := m.postgresFor(instanceID)
	if err != nil {
		return nil, err
	}
	var login postgresLogin
	switch role {
	case "", postgresRoleAdmin:
	case postgresRoleMuster:
		login = ip.runtime
	case postgresRoleOwner:
		login = ip.owner
	default:
		return nil, fmt.Errorf("role must be %q, %q or %q, got %q", postgresRoleAdmin, postgresRoleMuster, postgresRoleOwner, role)
	}
	return runPostgresQuery(ctx, m.postgres.connConfig(ip.database, login), sql, params)
}

// postgresUnavailableReason reports why the run cannot give a scenario a
// database, or "" when it can.
func (m *musterInstanceManager) postgresUnavailableReason() string {
	return m.postgres.unavailableReason()
}

// UsePostgresDSN makes the run's Postgres the running server dsn (an admin
// DSN) names, in place of PostgresDSNEnv or a server the harness starts.
// Takes effect before the first scenario that needs Postgres starts.
func (m *musterInstanceManager) UsePostgresDSN(dsn string) {
	m.postgres.dsn = dsn
}

// stopPostgresServer stops the server the harness started, at the end of the
// run.
func (m *musterInstanceManager) stopPostgresServer() error {
	return m.postgres.stop(func(port int) { m.releasePort(port, postgresServerPortOwner, m.logger) })
}

// postgresEnv is muster serve's MUSTER_POSTGRES_DSN and
// MUSTER_POSTGRES_MIGRATE_DSN when startPostgres gave the instance a
// database, none otherwise.
func postgresEnv(configPath string) []string {
	data, err := os.ReadFile(filepath.Join(configPath, postgresEnvFile)) //nolint:gosec // the harness's own file
	if err != nil {
		return nil
	}
	return strings.Fields(string(data))
}

// isHarnessPostgresEnv reports whether e sets one of the Postgres variables
// the harness owns: muster's DSNs come from postgresEnv alone, and the admin
// DSN stays with the harness.
func isHarnessPostgresEnv(e string) bool {
	for _, name := range []string{musterPostgresDSNEnv, musterPostgresMigrateDSNEnv, PostgresDSNEnv} {
		if strings.HasPrefix(e, name+"=") {
			return true
		}
	}
	return false
}

// needsPostgres reports whether the scenario declares pre_configuration.postgres.
func needsPostgres(scenario TestScenario) bool {
	return scenario.PreConfiguration != nil && scenario.PreConfiguration.Postgres
}

// postgresContextKey is the scenario context entry that names the scenario's
// database and roles: {{ .postgres.database }}, {{ .postgres.owner_role }}
// and {{ .postgres.muster_role }}, so a statement can grant the runtime role
// what migrations would.
const postgresContextKey = "postgres"

// storePostgresNames stores the names of the instance's database and roles in
// the scenario context; an instance without a database stores nothing.
func (r *testRunner) storePostgresNames(scenarioContext *ScenarioContext, instance *MusterInstance) {
	m, ok := r.instanceManager.(*musterInstanceManager)
	if !ok {
		return
	}
	ip, err := m.postgresFor(instance.ID)
	if err != nil {
		return
	}
	scenarioContext.StoreResult(postgresContextKey, map[string]interface{}{
		"database":    ip.database,
		"owner_role":  ip.owner.name,
		"muster_role": ip.runtime.name,
	})
}

// postgresUnavailableReason reports why the scenario's database cannot be
// had in this run, or "" when it can or the scenario needs none.
func (r *testRunner) postgresUnavailableReason(scenario TestScenario) string {
	if !needsPostgres(scenario) {
		return ""
	}
	provider, ok := r.instanceManager.(interface{ postgresUnavailableReason() string })
	if !ok {
		return "no Postgres for this run: its instance manager provides none"
	}
	return provider.postgresUnavailableReason()
}
