package testing

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// The tests in this file run against a real Postgres server: the one
// MUSTER_TEST_POSTGRES_DSN names (the test-envtest CI job's service
// container), or, for TestPostgresLocalServer, one the harness starts from
// initdb and postgres on PATH. Without them they are skipped.

// requirePostgresDSN is the admin DSN of the test server, or skips the test.
func requirePostgresDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(PostgresDSNEnv)
	if dsn == "" {
		t.Skipf("%s is not set: no Postgres server to test against", PostgresDSNEnv)
	}
	return dsn
}

// postgresEnvMap is an instance's Postgres environment by variable.
func postgresEnvMap(t *testing.T, dir string) map[string]string {
	t.Helper()
	env := map[string]string{}
	for _, e := range postgresEnv(dir) {
		name, value, _ := strings.Cut(e, "=")
		env[name] = value
	}
	return env
}

func TestPostgresServerGivesEachInstanceItsDatabase(t *testing.T) {
	m := newPostgresTestManager(t, requirePostgresDSN(t))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pre := &MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{Postgres: true}}
	dirA, dirB := t.TempDir(), t.TempDir()
	require.NoError(t, m.startPostgres(ctx, "test-pg-a-1", dirA, pre, m.logger))
	t.Cleanup(func() { m.stopPostgres("test-pg-a-1", m.logger) })
	require.NoError(t, m.startPostgres(ctx, "test-pg-b-1", dirB, pre, m.logger))
	t.Cleanup(func() { m.stopPostgres("test-pg-b-1", m.logger) })
	a, err := m.postgresFor("test-pg-a-1")
	require.NoError(t, err)
	b, err := m.postgresFor("test-pg-b-1")
	require.NoError(t, err)

	// muster's two DSNs go through the relay, as the runtime and the owner role.
	env := postgresEnvMap(t, dirA)
	for variable, wantUser := range map[string]string{musterPostgresDSNEnv: a.runtime.name, musterPostgresMigrateDSNEnv: a.owner.name} {
		u, err := url.Parse(env[variable])
		require.NoError(t, err, variable)
		require.Equal(t, a.relay.addr(), u.Host, variable)
		conn, err := pgx.Connect(ctx, env[variable])
		require.NoError(t, err, variable)
		var user, database string
		require.NoError(t, conn.QueryRow(ctx, "SELECT current_user, current_database()").Scan(&user, &database))
		require.Equal(t, wantUser, user, variable)
		require.Equal(t, a.database, database, variable)
		require.NoError(t, conn.Close(ctx))
	}

	// The owner migrates and grants the runtime role SELECT and INSERT.
	_, err = m.QueryPostgres(ctx, "test-pg-a-1", postgresRoleOwner,
		"CREATE TABLE history (seq int PRIMARY KEY, at timestamptz, state text, data bytea, amount numeric, doc jsonb, tags text[]); GRANT SELECT, INSERT ON history TO "+a.runtime.name, nil)
	require.NoError(t, err)
	at := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	inserted, err := m.QueryPostgres(ctx, "test-pg-a-1", postgresRoleMuster,
		"INSERT INTO history VALUES ($1, $2, $3, $4, $5, $6, $7)",
		[]interface{}{1, at, "waiting", []byte{1, 2}, "1.50", map[string]interface{}{"k": "v"}, []string{"a", "b"}})
	require.NoError(t, err)
	require.Equal(t, int64(1), inserted["affected"])
	require.Equal(t, 0, inserted["count"])

	// The runtime role may neither change history nor create anything.
	for _, statement := range []string{"UPDATE history SET state = 'done'", "DELETE FROM history", "CREATE TABLE other (i int)"} {
		_, err = m.QueryPostgres(ctx, "test-pg-a-1", postgresRoleMuster, statement, nil)
		require.ErrorContains(t, err, "permission denied", statement)
	}

	selected, err := m.QueryPostgres(ctx, "test-pg-a-1", "", "SELECT * FROM history WHERE state = $1", []interface{}{"waiting"})
	require.NoError(t, err)
	require.Equal(t, 1, selected["count"])
	require.Equal(t, map[string]interface{}{
		"seq": int64(1), "at": "2026-11-23T09:00:00Z", "state": "waiting", "data": "AQI=",
		"amount": 1.5, "doc": map[string]interface{}{"k": "v"}, "tags": []interface{}{"a", "b"},
	}, selected["rows"].([]interface{})[0])
	multi, err := m.QueryPostgres(ctx, "test-pg-a-1", postgresRoleAdmin, "SELECT 1; SELECT seq FROM history", nil)
	require.NoError(t, err)
	require.Equal(t, []interface{}{map[string]interface{}{"seq": int64(1)}}, multi["rows"], "several statements answer the last")
	_, err = m.QueryPostgres(ctx, "test-pg-a-1", "superuser", "SELECT 1", nil)
	require.ErrorContains(t, err, "role must be")

	// Another instance's roles cannot even connect to the database.
	_, err = runPostgresQuery(ctx, m.postgres.connConfig(a.database, b.runtime), "SELECT 1", nil)
	require.ErrorContains(t, err, "permission denied for database")

	// The scenario's templates name the database and the roles.
	scenarioContext := NewScenarioContext()
	(&testRunner{instanceManager: m}).storePostgresNames(scenarioContext, &MusterInstance{ID: "test-pg-a-1"})
	require.Equal(t, map[string]interface{}{"database": a.database, "owner_role": a.owner.name, "muster_role": a.runtime.name},
		scenarioContext.GetAllStoredResults()[postgresContextKey])

	// Cut off, muster's connection breaks and a new one is refused; the
	// harness still reaches the database.
	tools := NewTestToolsHandler(m, &MusterInstance{ID: "test-pg-a-1"}, false, m.logger)
	conn, err := pgx.Connect(ctx, env[musterPostgresDSNEnv])
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.Background()) }()
	cut, err := tools.HandleTestTool(ctx, TestToolSetPostgresReachable, map[string]interface{}{"reachable": false})
	require.NoError(t, err)
	require.Equal(t, a.relay.addr(), cut.(map[string]interface{})["address"])
	require.Equal(t, false, cut.(map[string]interface{})["reachable"])
	_, err = conn.Exec(ctx, "SELECT 1")
	require.Error(t, err, "the relayed connection survived the cut")
	_, err = pgx.Connect(ctx, env[musterPostgresMigrateDSNEnv])
	require.Error(t, err, "the migrations DSN still connects")
	counted, err := tools.HandleTestTool(ctx, TestToolQueryPostgres, map[string]interface{}{"sql": "SELECT count(*) AS n FROM history", "role": "muster"})
	require.NoError(t, err)
	require.Equal(t, []interface{}{map[string]interface{}{"n": int64(1)}}, counted.(map[string]interface{})["rows"])
	_, err = tools.HandleTestTool(ctx, TestToolSetPostgresReachable, map[string]interface{}{"reachable": true})
	require.NoError(t, err)
	again, err := pgx.Connect(ctx, env[musterPostgresDSNEnv])
	require.NoError(t, err)
	require.NoError(t, again.Close(ctx))

	// The end of the instance drops its database and both roles, connections and all.
	held, err := pgx.ConnectConfig(ctx, m.postgres.connConfig(a.database, a.owner))
	require.NoError(t, err)
	defer func() { _ = held.Close(context.Background()) }()
	m.stopPostgres("test-pg-a-1", m.logger)
	gone, err := m.QueryPostgres(ctx, "test-pg-b-1", postgresRoleAdmin,
		"SELECT (SELECT count(*) FROM pg_database WHERE datname = $1) + (SELECT count(*) FROM pg_roles WHERE rolname IN ($2, $3)) AS left", []interface{}{a.database, a.owner.name, a.runtime.name})
	require.NoError(t, err)
	require.Equal(t, int64(0), gone["rows"].([]interface{})[0].(map[string]interface{})["left"])
	_, err = m.postgresFor("test-pg-a-1")
	require.Error(t, err)
}

func TestPostgresServerRefusesAnUnfitAdmin(t *testing.T) {
	dsn := requirePostgresDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg, err := parseAdminDSN(dsn)
	require.NoError(t, err)

	// A wrong password fails at once rather than after the start timeout.
	wrong := cfg.Copy()
	wrong.Password = "not-the-password"
	started := time.Now()
	err = waitForPostgres(ctx, wrong, nil)
	require.Error(t, err)
	require.Less(t, time.Since(started), 30*time.Second)

	// A role that is not a superuser cannot host the scenarios.
	admin := &postgresServer{admin: cfg}
	suffix, err := randomHex(4)
	require.NoError(t, err)
	login, err := newPostgresLogin("mt_not_a_superuser_" + suffix)
	require.NoError(t, err)
	require.NoError(t, admin.exec(ctx, cfg, "CREATE ROLE "+login.name+" LOGIN PASSWORD '"+login.password+"'"))
	t.Cleanup(func() { _ = admin.exec(context.Background(), cfg, "DROP ROLE IF EXISTS "+login.name) })
	err = waitForPostgres(ctx, admin.connConfig("postgres", login), nil)
	require.ErrorContains(t, err, "not a superuser")
}

func TestPostgresLocalServer(t *testing.T) {
	if _, reason := localPostgresBinaries(os.Geteuid()); reason != "" {
		t.Skip(reason)
	}
	m := newPostgresTestManager(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pre := &MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{Postgres: true}}
	dir := t.TempDir()
	require.NoError(t, m.startPostgres(ctx, "test-pg-local-1", dir, pre, m.logger))
	local := m.postgres.local
	require.NotNil(t, local, "the harness started no server")
	require.FileExists(t, local.logPath)

	_, err := m.QueryPostgres(ctx, "test-pg-local-1", postgresRoleOwner, "CREATE TABLE t (i int); INSERT INTO t VALUES (1), (2)", nil)
	require.NoError(t, err)
	settings, err := m.QueryPostgres(ctx, "test-pg-local-1", postgresRoleAdmin,
		"SELECT current_setting('shared_buffers') AS shared_buffers, current_setting('fsync') AS fsync, current_setting('max_connections') AS max_connections", nil)
	require.NoError(t, err)
	require.Equal(t, map[string]interface{}{"shared_buffers": "16MB", "fsync": "off", "max_connections": "50"}, settings["rows"].([]interface{})[0])
	conn, err := pgx.Connect(ctx, postgresEnvMap(t, dir)[musterPostgresDSNEnv])
	require.NoError(t, err)
	require.NoError(t, conn.Close(ctx))

	m.stopPostgres("test-pg-local-1", m.logger)
	require.NoError(t, m.stopPostgresServer())
	select {
	case <-local.done:
	default:
		t.Fatal("postgres still runs after the run's end")
	}
	var exitErr interface{ ExitCode() int }
	if errors.As(local.waitErr, &exitErr) {
		t.Fatalf("postgres did not shut down cleanly: %v%s", local.waitErr, local.logTail())
	}
}
