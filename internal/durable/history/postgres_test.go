package history

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// postgresDSNEnv names an admin DSN of a Postgres server the tests create
// their databases on, the same variable the scenario runner reads. Without it
// the Postgres tests are skipped.
const postgresDSNEnv = "MUSTER_TEST_POSTGRES_DSN"

// testDatabase creates a database owned by a new login role that is not a
// superuser (the shape of an application database), and returns that role's
// DSN. Both are dropped when the test ends.
func testDatabase(t *testing.T) string {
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
	ident := pgx.Identifier{name}.Sanitize()
	_, err = conn.Exec(ctx, "CREATE ROLE "+ident+" LOGIN PASSWORD '"+password+"'")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "CREATE DATABASE "+ident+" OWNER "+ident)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)")
		_, _ = conn.Exec(ctx, "DROP ROLE IF EXISTS "+ident)
	})

	u, err := url.Parse(admin)
	require.NoError(t, err, "%s must be a URL", postgresDSNEnv)
	u.User = url.UserPassword(name, password)
	u.Path = "/" + name
	return u.String()
}

func openTestStore(t *testing.T) (*Postgres, string) {
	t.Helper()
	dsn := testDatabase(t)
	s, err := OpenPostgres(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	return s, dsn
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
	dsn := testDatabase(t)
	ctx := context.Background()
	errs := make(chan error, 3)
	for range 3 {
		go func() {
			s, err := OpenPostgres(ctx, dsn)
			if err == nil {
				s.Close()
			}
			errs <- err
		}()
	}
	for range 3 {
		require.NoError(t, <-errs)
	}
}

func TestOpenPostgresFailsOnAnUnreachableServer(t *testing.T) {
	_, err := OpenPostgres(context.Background(), "postgres://nobody:x@127.0.0.1:1/none?connect_timeout=1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to reach the history database")

	_, err = OpenPostgres(context.Background(), "postgres://%zz")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to configure the history database")
}
