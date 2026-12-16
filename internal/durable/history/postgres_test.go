package history

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// postgresDSNEnv names an admin DSN of a Postgres server the tests create
// their databases on, the same variable the scenario runner reads. Without it
// the Postgres tests are skipped.
const postgresDSNEnv = "MUSTER_TEST_POSTGRES_DSN"

// testDatabase creates an isolated database with an unprivileged owner.
// With separateRoles, the runtime login owns no database objects.
func testDatabase(t *testing.T, separateRoles bool) Options {
	t.Helper()
	admin := os.Getenv(postgresDSNEnv)
	if admin == "" {
		t.Skipf("%s is not set", postgresDSNEnv)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) })

	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "history_test_" + hex.EncodeToString(b)
	password := hex.EncodeToString(b) + hex.EncodeToString(b)
	u, err := url.Parse(admin)
	require.NoError(t, err, "%s must be a URL", postgresDSNEnv)
	u.Path = "/" + name
	createLogin := func(role string) string {
		ident := pgx.Identifier{role}.Sanitize()
		_, err := conn.Exec(ctx, "CREATE ROLE "+ident+" LOGIN PASSWORD '"+password+"'")
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := conn.Exec(ctx, "DROP ROLE "+ident)
			assert.NoError(t, err)
		})
		u.User = url.UserPassword(role, password)
		return u.String()
	}

	ownerDSN := createLogin(name)
	opts := Options{DSN: ownerDSN}
	if separateRoles {
		opts = Options{DSN: createLogin(name + ` Runtime"user`), MigrateDSN: ownerDSN}
	}
	ident := pgx.Identifier{name}.Sanitize()
	_, err = conn.Exec(ctx, "CREATE DATABASE "+ident+" OWNER "+ident)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := conn.Exec(ctx, "DROP DATABASE "+ident+" WITH (FORCE)")
		assert.NoError(t, err)
	})
	return opts
}

func openTestStore(t *testing.T) (*Postgres, string) {
	t.Helper()
	opts := testDatabase(t, false)
	s, err := OpenPostgres(context.Background(), opts)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	return s, opts.DSN
}

func TestPostgresStore(t *testing.T) {
	s, _ := openTestStore(t)
	testStore(t, s)
}

func TestPostgresRefusesUpdateDeleteAndTruncate(t *testing.T) {
	s, dsn := openTestStore(t)
	ctx := context.Background()
	require.NoError(t, s.Append(ctx, entry("run-1", 1, KindEntered, "A")))

	// The role the store connects with owns the database and the table,
	// and still may not change a row.
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	for _, stmt := range []string{
		"UPDATE " + TableName + " SET state = 'TAMPERED' WHERE run_uid = 'run-1'",
		"DELETE FROM " + TableName + " WHERE run_uid = 'run-1'",
		"TRUNCATE " + TableName,
	} {
		_, err := conn.Exec(ctx, stmt)
		require.Error(t, err, stmt)
		assert.Contains(t, err.Error(), "permission denied", stmt)
	}

	// Should the privileges come back, the trigger still refuses.
	_, err = conn.Exec(ctx, "GRANT UPDATE, DELETE, TRUNCATE ON "+TableName+" TO CURRENT_USER")
	require.NoError(t, err)
	for _, stmt := range []string{
		"UPDATE " + TableName + " SET state = 'TAMPERED' WHERE run_uid = 'run-1'",
		"DELETE FROM " + TableName + " WHERE run_uid = 'run-1'",
		"TRUNCATE " + TableName,
	} {
		_, err := conn.Exec(ctx, stmt)
		require.Error(t, err, stmt)
		assert.Contains(t, err.Error(), "permission denied", stmt)
	}

	got, err := s.List(ctx, "run-1")
	require.NoError(t, err)
	assert.Equal(t, []string{"1:entered:A:"}, summary(got))

	// The revisions table is append-only in the same way.
	require.NoError(t, s.PutRevision(ctx, Revision{ProcedureUID: "p", Generation: 1, Namespace: "n", Procedure: "p", Spec: []byte(`{}`), At: t0}))
	for _, stmt := range []string{
		"UPDATE " + RevisionsTableName + " SET spec = '{}' WHERE procedure_uid = 'p'",
		"DELETE FROM " + RevisionsTableName,
		"TRUNCATE " + RevisionsTableName,
	} {
		_, err := conn.Exec(ctx, stmt)
		require.Error(t, err, stmt)
		assert.Contains(t, err.Error(), "permission denied", stmt)
	}
}

func TestPostgresWithSeparateRuntimeRole(t *testing.T) {
	ctx := t.Context()
	opts := testDatabase(t, true)
	s, err := OpenPostgres(ctx, opts)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	testStore(t, s)
	testRevisions(t, s)

	v, err := schemaVersion(ctx, s.pool)
	require.NoError(t, err)
	require.Equal(t, SchemaVersion(), v)
	for _, table := range []string{TableName, RevisionsTableName} {
		for _, stmt := range []string{
			"UPDATE " + table + " SET namespace = 'changed' WHERE false",
			"DELETE FROM " + table + " WHERE false",
			"TRUNCATE " + table,
		} {
			assertPermissionDenied(t, s.pool, stmt, table)
		}
	}
	assertPermissionDenied(t, s.pool, "INSERT INTO "+schemaTable+" (version) VALUES (99)", schemaTable)
	s.Close()

	// Simulate a lost grant between starts. Reopening an up-to-date schema
	// must restore it, and preserve the existing history and revisions.
	owner, err := pgx.Connect(ctx, opts.MigrateDSN)
	require.NoError(t, err)
	defer func() { _ = owner.Close(ctx) }()
	runtime, err := pgx.ParseConfig(opts.DSN)
	require.NoError(t, err)
	_, err = owner.Exec(ctx, "REVOKE INSERT ON "+TableName+" FROM "+pgx.Identifier{runtime.User}.Sanitize())
	require.NoError(t, err)
	reopened, err := OpenPostgres(ctx, opts)
	require.NoError(t, err)
	t.Cleanup(reopened.Close)
	require.NoError(t, reopened.Append(ctx, entry("after-restart", 1, KindEntered, "A")))
	rows, err := reopened.List(ctx, "after-restart")
	require.NoError(t, err)
	assert.Equal(t, []string{"1:entered:A:"}, summary(rows))
	_, found, err := reopened.GetRevision(ctx, "uid-p", 1)
	require.NoError(t, err)
	assert.True(t, found)
}

func assertPermissionDenied(t *testing.T, pool *pgxpool.Pool, stmt, table string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), stmt)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, stmt)
	assert.Equal(t, "42501", pgErr.Code, stmt)
	// The trigger adds an explanation. The ACL must refuse this first.
	assert.Equal(t, "permission denied for table "+table, pgErr.Message, stmt)
}

func TestPostgresStoresNoStateAsNull(t *testing.T) {
	s, dsn := openTestStore(t)
	ctx := context.Background()
	require.NoError(t, s.Append(ctx, Entry{RunUID: "r", Seq: 1, At: t0, Kind: KindEnded,
		Namespace: "n", Run: "r", Procedure: "p", Revision: "1", Mode: "live", Outcome: "done"}))
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()
	var nulls bool
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT state IS NULL AND step IS NULL AND attempt IS NULL AND tool IS NULL AND arguments IS NULL FROM "+TableName+" WHERE run_uid = 'r'",
	).Scan(&nulls))
	assert.True(t, nulls)
}

func TestMigrateIsIdempotentAndRefusesNewerSchemas(t *testing.T) {
	_, dsn := openTestStore(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()

	require.NoError(t, Migrate(ctx, pool), "a second migration finds nothing to do")
	v, err := schemaVersion(ctx, pool)
	require.NoError(t, err)
	assert.Equal(t, SchemaVersion(), v)

	_, err = pool.Exec(ctx, "INSERT INTO "+schemaTable+" (version) VALUES ($1)", SchemaVersion()+1)
	require.NoError(t, err)
	assert.ErrorIs(t, Migrate(ctx, pool), ErrSchemaNewer)
}

func TestMigrateConcurrently(t *testing.T) {
	for _, tc := range []struct {
		name          string
		separateRoles bool
	}{{"single role", false}, {"separate roles", true}} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testDatabase(t, tc.separateRoles)
			ctx := t.Context()
			errs := make(chan error, 3)
			for range 3 {
				go func() {
					s, err := OpenPostgres(ctx, opts)
					if err == nil {
						s.Close()
					}
					errs <- err
				}()
			}
			for range 3 {
				require.NoError(t, <-errs)
			}
		})
	}
}

func TestOpenPostgresFailsOnAnUnreachableServer(t *testing.T) {
	_, err := OpenPostgres(context.Background(), Options{DSN: "postgres://nobody:x@127.0.0.1:1/none?connect_timeout=1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to reach the history database")

	_, err = OpenPostgres(context.Background(), Options{DSN: "postgres://%zz"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to configure the history database")
}

func TestPostgresRevisions(t *testing.T) {
	s, _ := openTestStore(t)
	testRevisions(t, s)
}
func TestPostgresMigrationsTraceStartup(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, provider.Shutdown(context.WithoutCancel(t.Context())))
	})

	for _, separateOwner := range []bool{false, true} {
		options := testDatabase(t, separateOwner)
		recorder.Reset()
		store, err := OpenPostgres(t.Context(), options)
		require.NoError(t, err)
		t.Cleanup(store.Close)

		spans := recorder.Ended()
		var migration sdktrace.ReadOnlySpan
		for _, span := range spans {
			if span.Name() == "postgres.migrate" {
				require.Nil(t, migration)
				migration = span
			}
		}
		require.NotNil(t, migration)
		require.False(t, migration.Parent().IsValid())

		var databaseChildren int
		for _, span := range spans {
			if span.Parent().SpanID() == migration.SpanContext().SpanID() && span.SpanKind() == trace.SpanKindClient {
				databaseChildren++
			}
		}
		require.Positive(t, databaseChildren)
		if !separateOwner {
			_, err := store.pool.Exec(t.Context(), "INSERT INTO "+schemaTable+" (version) VALUES ($1)", SchemaVersion()+1)
			require.NoError(t, err)
			recorder.Reset()

			_, err = OpenPostgres(t.Context(), options)
			require.ErrorIs(t, err, ErrSchemaNewer)
			ended := recorder.Ended()
			require.NotEmpty(t, ended)
			last := ended[len(ended)-1]
			require.Equal(t, "postgres.migrate", last.Name())
			require.Equal(t, codes.Error, last.Status().Code)
			require.Empty(t, last.Status().Description)
			require.Empty(t, last.Events())
		}
	}
}
