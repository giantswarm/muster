package testing

import (
	"context"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

// newPostgresTestManager is a manager whose Postgres is the server dsn names
// ("" for none), on its own base port.
func newPostgresTestManager(t *testing.T, dsn string) *musterInstanceManager {
	t.Helper()
	t.Setenv(PostgresDSNEnv, dsn)
	mgr, err := NewMusterInstanceManagerWithConfig(false, 39200, NewSilentLogger(false, false), false, time.Second)
	require.NoError(t, err)
	m := mgr.(*musterInstanceManager)
	t.Cleanup(func() { _ = m.Cleanup() })
	return m
}

var postgresIdentifier = regexp.MustCompile(`^[a-z0-9_]{1,63}$`)

func TestPostgresNamesAreUniqueIdentifiers(t *testing.T) {
	long := "test-" + strings.Repeat("a-very-long-scenario-name-", 4)
	seen := map[string]bool{}
	for _, id := range []string{"test-workflow-run-1", long + "1", long + "2", "TEST/Ünïcode-1"} {
		database, owner, runtime := postgresNames(id)
		for _, name := range []string{database, owner, runtime} {
			require.Regexp(t, postgresIdentifier, name)
			require.False(t, seen[name], "name %s given twice", name)
			seen[name] = true
		}
		require.Equal(t, database+"_owner", owner)
		require.Equal(t, database+"_muster", runtime)
		again, _, _ := postgresNames(id)
		require.Equal(t, database, again, "names must be stable for an instance")
	}
}

func TestJSONValue(t *testing.T) {
	at := time.Date(2026, 11, 23, 9, 0, 0, 500, time.FixedZone("CET", 3600))
	cases := []struct {
		name string
		in   interface{}
		want interface{}
	}{
		{"nil", nil, nil},
		{"bool", true, true},
		{"text", "x", "x"},
		{"int2", int16(-2), int64(-2)},
		{"int4", int32(4), int64(4)},
		{"int8", int64(8), int64(8)},
		{"oid", uint32(26), int64(26)},
		{"float4", float32(1.5), 1.5},
		{"float8 NaN", math.NaN(), "NaN"},
		{"float8 infinity", math.Inf(1), "+Inf"},
		{"timestamptz in UTC", at, "2026-11-23T08:00:00.0000005Z"},
		{"bytea", []byte{0, 1, 2}, "AAEC"},
		{"uuid", [16]byte{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0, 0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0}, "12345678-9abc-def0-1234-56789abcdef0"},
		{"infinity", pgtype.Infinity, "infinity"},
		{"json", map[string]interface{}{"at": at, "n": int32(1)}, map[string]interface{}{"at": "2026-11-23T08:00:00.0000005Z", "n": int64(1)}},
		{"array", []interface{}{int32(1), nil, "x"}, []interface{}{int64(1), nil, "x"}},
		{"interval (driver.Valuer)", pgtype.Interval{Days: 1, Microseconds: 3600e6, Valid: true}, "1 day 01:00:00"},
		{"a NULL Valuer", pgtype.Interval{Days: 1}, nil},
		{"anything else", struct{ A int }{1}, "{1}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, jsonValue(tc.in))
		})
	}
	require.Equal(t, "x://y", jsonValue(&url.URL{Scheme: "x", Host: "y"}), "a fmt.Stringer is its text")
}

func TestPgNumericValue(t *testing.T) {
	for in, want := range map[string]interface{}{
		"42":        int64(42),
		"4200":      int64(4200),
		"1.50":      1.5,
		"2.00":      float64(2),
		"NaN":       "NaN",
		"Infinity":  "infinity",
		"-Infinity": "-infinity",
	} {
		var n pgtype.Numeric
		require.NoError(t, n.Scan(in), in)
		require.Equal(t, want, jsonValue(n), in)
	}
	require.Nil(t, pgNumericValue(pgtype.Numeric{}), "NULL")
}

func TestDecodeRowsByColumnType(t *testing.T) {
	fields := []pgconn.FieldDescription{
		{Name: "id", DataTypeOID: pgtype.Int4OID, Format: pgtype.TextFormatCode},
		{Name: "name", DataTypeOID: pgtype.TextOID, Format: pgtype.TextFormatCode},
		{Name: "data", DataTypeOID: pgtype.ByteaOID, Format: pgtype.TextFormatCode},
		{Name: "custom_text", DataTypeOID: 999999, Format: pgtype.TextFormatCode},
		{Name: "custom_binary", DataTypeOID: 999999, Format: pgtype.BinaryFormatCode},
	}
	rows, err := decodeRows(pgtype.NewMap(), fields, [][][]byte{
		{[]byte("42"), []byte("a"), []byte(`\x0102`), []byte("t"), {7}},
		{nil, nil, nil, nil, nil},
	})
	require.NoError(t, err)
	require.Equal(t, []interface{}{
		map[string]interface{}{"id": int64(42), "name": "a", "data": "AQI=", "custom_text": "t", "custom_binary": "Bw=="},
		map[string]interface{}{"id": nil, "name": nil, "data": nil, "custom_text": nil, "custom_binary": nil},
	}, rows)

	_, err = decodeRows(pgtype.NewMap(), fields[:1], [][][]byte{{[]byte("not a number")}})
	require.ErrorContains(t, err, "column id")
}

func TestLocalPostgresBinaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		_, reason := localPostgresBinaries(1000)
		require.Contains(t, reason, "only on Unix")
		return
	}
	t.Run("root", func(t *testing.T) {
		_, reason := localPostgresBinaries(0)
		require.Contains(t, reason, "refuses to run as root")
		require.Contains(t, reason, PostgresDSNEnv)
	})
	t.Run("directory without the binaries", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(PostgresBinEnv, dir)
		_, reason := localPostgresBinaries(1000)
		require.Contains(t, reason, "has no executable initdb")
	})
	t.Run("directory with the binaries", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{"initdb", "postgres"} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o700)) //nolint:gosec // a fake binary
		}
		t.Setenv(PostgresBinEnv, dir)
		bins, reason := localPostgresBinaries(1000)
		require.Empty(t, reason)
		require.Equal(t, filepath.Join(dir, "postgres"), bins.postgres)
	})
	t.Run("nothing on PATH", func(t *testing.T) {
		t.Setenv(PostgresBinEnv, "")
		t.Setenv("PATH", t.TempDir())
		_, reason := localPostgresBinaries(1000)
		require.Equal(t, noPostgresReason, reason)
	})
}

// fakePostgresBinaries writes an initdb and a postgres shell script into a
// directory of their own.
func fakePostgresBinaries(t *testing.T, initdb, postgres string) postgresBinaries {
	t.Helper()
	dir := t.TempDir()
	bins := postgresBinaries{initdb: filepath.Join(dir, "initdb"), postgres: filepath.Join(dir, "postgres")}
	require.NoError(t, os.WriteFile(bins.initdb, []byte("#!/bin/sh\n"+initdb+"\n"), 0o700))     //nolint:gosec // a fake binary
	require.NoError(t, os.WriteFile(bins.postgres, []byte("#!/bin/sh\n"+postgres+"\n"), 0o700)) //nolint:gosec // a fake binary
	return bins
}

func TestStartLocalPostgresReportsInitdbFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the harness starts Postgres only on Unix")
	}
	bins := fakePostgresBinaries(t, `echo "initdb: error: directory is not empty" >&2; exit 1`, "exit 1")
	_, _, err := startLocalPostgres(context.Background(), bins, filepath.Join(t.TempDir(), "postgres"), 20099)
	require.ErrorContains(t, err, "initdb failed")
	require.ErrorContains(t, err, "directory is not empty", "the log's end belongs in the error")
}

func TestLocalPostgresStopsByItsPID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the harness starts Postgres only on Unix")
	}
	// A postgres that runs until it is signalled, like the real one.
	bins := fakePostgresBinaries(t, `echo "$@"`, `echo "listening on $4"; exec sleep 300`)
	dir := filepath.Join(t.TempDir(), "postgres")
	local, cfg, err := startLocalPostgres(context.Background(), bins, dir, 20099)
	require.NoError(t, err)
	require.Equal(t, "postgres", cfg.User)
	require.Equal(t, uint16(20099), cfg.Port)
	require.NotZero(t, local.pid())
	require.NoFileExists(t, filepath.Join(dir, "superuser-password"), "the password file outlived initdb")
	require.NoError(t, local.stop())
	select {
	case <-local.done:
	default:
		t.Fatal("stop returned before postgres exited")
	}
	require.NoError(t, local.stop(), "stopping a stopped server is a no-op")
	require.Contains(t, local.logTail(), "--auth-host=scram-sha-256")
}

func TestPostgresUnavailableReason(t *testing.T) {
	t.Setenv(PostgresBinEnv, "")
	t.Setenv("PATH", t.TempDir())
	require.Empty(t, newPostgresServer("postgres://x@127.0.0.1/postgres").unavailableReason(), "a DSN is Postgres")
	require.NotEmpty(t, newPostgresServer("").unavailableReason())

	m := newPostgresTestManager(t, "")
	r := &testRunner{instanceManager: m}
	scenario := TestScenario{PreConfiguration: &MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{Postgres: true}}}
	require.NotEmpty(t, r.postgresUnavailableReason(scenario))
	require.Empty(t, r.postgresUnavailableReason(TestScenario{}), "a scenario without postgres needs none")
	m.UsePostgresDSN("postgres://x@127.0.0.1/postgres")
	require.Empty(t, r.postgresUnavailableReason(scenario))
	require.Contains(t, (&testRunner{}).postgresUnavailableReason(scenario), "provides none")

	// Without a database, nothing is stored for templates.
	scenarioContext := NewScenarioContext()
	r.storePostgresNames(scenarioContext, &MusterInstance{ID: "inst"})
	(&testRunner{}).storePostgresNames(scenarioContext, &MusterInstance{ID: "inst"})
	require.Empty(t, scenarioContext.GetAllStoredResults())
}

func TestParseAdminDSN(t *testing.T) {
	_, err := parseAdminDSN("postgres://u:secret@[::1")
	require.ErrorContains(t, err, "invalid Postgres admin DSN")
	require.NotContains(t, err.Error(), "secret", "the password stays out of errors")
	_, err = parseAdminDSN("host=/run/postgresql user=postgres")
	require.ErrorContains(t, err, "Unix socket")
	cfg, err := parseAdminDSN("postgres://postgres:pw@127.0.0.1:5433/postgres?sslmode=disable")
	require.NoError(t, err)
	require.Equal(t, 10*time.Second, cfg.ConnectTimeout)
	require.Equal(t, "127.0.0.1:5433", (&postgresServer{admin: cfg}).targetAddr())
}

func TestRelayDSNKeepsTheAdminDSNsTLS(t *testing.T) {
	login := postgresLogin{name: "mt_x_muster", password: "p@ss"}
	for mode, want := range map[string]string{"disable": "disable", "prefer": "prefer", "require": "require", "verify-full": "require"} {
		cfg, err := parseAdminDSN("postgres://postgres:pw@db.example:5432/postgres?sslmode=" + mode)
		require.NoError(t, err)
		dsn := (&postgresServer{admin: cfg}).relayDSN("127.0.0.1:20001", "mt_x", login)
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1:20001", u.Host)
		require.Equal(t, "/mt_x", u.Path)
		require.Equal(t, "mt_x_muster", u.User.Username())
		password, _ := u.User.Password()
		require.Equal(t, "p@ss", password)
		require.Equal(t, want, u.Query().Get("sslmode"), mode)
	}
}

func TestConnConfigActsAsTheLogin(t *testing.T) {
	cfg, err := parseAdminDSN("postgres://postgres:pw@127.0.0.1:5432/postgres")
	require.NoError(t, err)
	s := &postgresServer{admin: cfg}
	admin := s.connConfig("mt_x", postgresLogin{})
	require.Equal(t, "postgres", admin.User)
	require.Equal(t, "mt_x", admin.Database)
	owner := s.connConfig("mt_x", postgresLogin{name: "mt_x_owner", password: "o"})
	require.Equal(t, "mt_x_owner", owner.User)
	require.Equal(t, "o", owner.Password)
	require.Equal(t, "postgres", cfg.Database, "the admin's own configuration is left alone")
}

func TestPostgresEnvIsReadFromTheInstanceDirectory(t *testing.T) {
	dir := t.TempDir()
	require.Nil(t, postgresEnv(dir), "an instance without a database gets no DSN")
	content := musterPostgresDSNEnv + "=postgres://a:b@127.0.0.1:1/db\n" + musterPostgresMigrateDSNEnv + "=postgres://c:d@127.0.0.1:1/db\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, postgresEnvFile), []byte(content), 0o600))
	require.Equal(t, []string{
		"MUSTER_POSTGRES_DSN=postgres://a:b@127.0.0.1:1/db",
		"MUSTER_POSTGRES_MIGRATE_DSN=postgres://c:d@127.0.0.1:1/db",
	}, postgresEnv(dir))

	for e, want := range map[string]bool{
		"MUSTER_POSTGRES_DSN=x":         true,
		"MUSTER_POSTGRES_MIGRATE_DSN=x": true,
		"MUSTER_TEST_POSTGRES_DSN=x":    true,
		"MUSTER_POSTGRES_DSNX=x":        false,
		"PATH=/bin":                     false,
	} {
		require.Equal(t, want, isHarnessPostgresEnv(e), e)
	}
}

func TestStaleSweepCoversTheHarnessesPostgres(t *testing.T) {
	livePostgres := processInfo{PID: 103, PPID: 100, Args: args("/usr/lib/postgresql/18/bin/postgres -D /tmp/muster-test-2604742823/postgres/data -p 20099 -k /tmp/muster-test-2604742823/postgres")}
	orphanPostgres := processInfo{PID: 303, PPID: 1, Args: args("postgres -D /tmp/muster-test-4444/postgres/data -p 20099")}
	backend := processInfo{PID: 304, PPID: 303, Args: args("postgres: checkpointer")}
	ownPostgres := processInfo{PID: 600, PPID: 1, Args: args("/usr/lib/postgresql/18/bin/postgres -D /var/lib/postgresql/18/main")}

	require.True(t, isTestPostgres(livePostgres))
	require.False(t, isTestPostgres(backend))
	require.False(t, isTestPostgres(ownPostgres))
	stale := staleTestInstances([]processInfo{liveHarness, livePostgres, orphanPostgres, backend, ownPostgres}, 1)
	require.Equal(t, []processInfo{orphanPostgres}, stale)
}

func TestPostgresOnlyFilter(t *testing.T) {
	withPostgres := TestScenario{Name: "a", PreConfiguration: &MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{Postgres: true}}}
	without := TestScenario{Name: "b"}
	loader := NewTestScenarioLoader(false)
	require.Len(t, loader.FilterScenarios([]TestScenario{withPostgres, without}, TestConfiguration{}), 2)
	require.Equal(t, []TestScenario{withPostgres}, loader.FilterScenarios([]TestScenario{withPostgres, without}, TestConfiguration{PostgresOnly: true}))
}

func TestPostgresToolsRefuseBadArguments(t *testing.T) {
	m := newPostgresTestManager(t, "")
	h := NewTestToolsHandler(m, &MusterInstance{ID: "inst"}, false, NewSilentLogger(false, false))
	ctx := context.Background()
	for name, tc := range map[string]struct {
		tool string
		args map[string]interface{}
		want string
	}{
		"no sql":           {TestToolQueryPostgres, map[string]interface{}{}, "sql argument is required"},
		"params not list":  {TestToolQueryPostgres, map[string]interface{}{"sql": "SELECT 1", "params": "x"}, "params must be a list"},
		"role not string":  {TestToolQueryPostgres, map[string]interface{}{"sql": "SELECT 1", "role": 1}, "role must be"},
		"no database":      {TestToolQueryPostgres, map[string]interface{}{"sql": "SELECT 1"}, "declare pre_configuration.postgres: true"},
		"no reachable":     {TestToolSetPostgresReachable, map[string]interface{}{}, "reachable argument"},
		"no relay to open": {TestToolSetPostgresReachable, map[string]interface{}{"reachable": true}, "declare pre_configuration.postgres: true"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := h.HandleTestTool(ctx, tc.tool, tc.args)
			require.ErrorContains(t, err, tc.want)
		})
	}
	require.True(t, IsTestTool(TestToolQueryPostgres))
	require.True(t, IsTestTool(TestToolSetPostgresReachable))

	_, err := NewTestToolsHandler(nil, nil, false, NewSilentLogger(false, false)).HandleTestTool(ctx, TestToolQueryPostgres, map[string]interface{}{"sql": "SELECT 1"})
	require.ErrorContains(t, err, "not available")
}

func TestPostgresStartFailsWithoutPostgres(t *testing.T) {
	t.Setenv(PostgresBinEnv, "")
	t.Setenv("PATH", t.TempDir())
	m := newPostgresTestManager(t, "")
	pre := &MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{Postgres: true}}
	err := m.startPostgres(context.Background(), "inst", t.TempDir(), pre, m.logger)
	require.ErrorContains(t, err, "pre_configuration.postgres")
	require.NoError(t, m.startPostgres(context.Background(), "inst", t.TempDir(), nil, m.logger), "nothing to start without postgres")
	require.NoError(t, m.stopPostgresServer(), "nothing to stop")
}

func TestPostgresStartRefusesAnUnusableDSN(t *testing.T) {
	m := newPostgresTestManager(t, "host=/run/postgresql user=postgres")
	pre := &MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{Postgres: true}}
	err := m.startPostgres(context.Background(), "inst", t.TempDir(), pre, m.logger)
	require.ErrorContains(t, err, "Unix socket")
}
