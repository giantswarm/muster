package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// DSNEnv names an admin DSN of the Postgres server the tests create their
// databases on.
const DSNEnv = "MUSTER_TEST_POSTGRES_DSN"

// serverLock is the advisory lock that gives a test process the server.
const serverLock = 0x6d7573746572 // "muster"

var (
	serverOnce sync.Once
	// server holds serverLock until the test process ends.
	server    *pgx.Conn
	serverErr error
)

// holdServer waits until this test process has the server to itself, and
// keeps it until the process ends. The run store reads events up to the
// oldest transaction in flight on the whole server (pg_current_snapshot
// spans its databases), so another test process on the server would hold
// this one's reads back.
func holdServer(ctx context.Context, admin string) error {
	serverOnce.Do(func() {
		server, serverErr = pgx.Connect(ctx, admin)
		if serverErr == nil {
			_, serverErr = server.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(serverLock))
		}
	})
	return serverErr
}

// Database creates a database owned by a login of its own and returns that
// owner's DSN; with separateRoles also a second login's that owns nothing,
// granted CONNECT, as runtime ("" without). The test is skipped when DSNEnv
// is unset. Test processes that share the server take turns: the first
// Database of a process waits for the server.
func Database(t testing.TB, separateRoles bool) (owner, runtime string) {
	t.Helper()
	admin := os.Getenv(DSNEnv)
	if admin == "" {
		t.Skipf("%s is not set", DSNEnv)
	}
	ctx := context.Background()
	require.NoError(t, holdServer(ctx, admin))
	conn, err := pgx.Connect(ctx, admin)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) })

	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "runstore_test_" + hex.EncodeToString(b)
	password := hex.EncodeToString(b) + hex.EncodeToString(b)
	u, err := url.Parse(admin)
	require.NoError(t, err, "%s must be a URL", DSNEnv)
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

	owner = createLogin(name)
	if separateRoles {
		runtime = createLogin(name + "_runtime")
	}
	ident := pgx.Identifier{name}.Sanitize()
	_, err = conn.Exec(ctx, "CREATE DATABASE "+ident+" OWNER "+ident)
	require.NoError(t, err)
	if separateRoles {
		_, err = conn.Exec(ctx, "GRANT CONNECT ON DATABASE "+ident+" TO "+pgx.Identifier{name + "_runtime"}.Sanitize())
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		_, err := conn.Exec(ctx, "DROP DATABASE "+ident+" WITH (FORCE)")
		assert.NoError(t, err)
	})
	return owner, runtime
}
