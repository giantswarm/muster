package runstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// postgresDSNEnv names an admin DSN of a Postgres server the tests create
// their databases on, the variable CI and the scenario runner set. Without it
// the Postgres tests are skipped.
const postgresDSNEnv = "MUSTER_TEST_POSTGRES_DSN"

// testDatabase creates a database owned by a role of its own and returns its
// options: with separateRoles, a second login that owns nothing is the
// runtime role and the owner applies the schema.
func testDatabase(t *testing.T, separateRoles bool) PostgresOptions {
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
	name := "runstore_test_" + hex.EncodeToString(b)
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
	opts := PostgresOptions{DSN: ownerDSN, Now: func() time.Time { return t0 }}
	if separateRoles {
		opts.DSN, opts.MigrateDSN = createLogin(name+"_runtime"), ownerDSN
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
	return opts
}

func openTestPostgres(t *testing.T, separateRoles bool) *Postgres {
	t.Helper()
	s, err := OpenPostgres(context.Background(), testDatabase(t, separateRoles))
	require.NoError(t, err)
	t.Cleanup(s.Close)
	return s
}

func TestPostgresStore(t *testing.T) {
	testStore(t, func(t *testing.T) Store { return openTestPostgres(t, false) })
}

func TestPostgresStoreWithASeparateOwner(t *testing.T) {
	testStore(t, func(t *testing.T) Store { return openTestPostgres(t, true) })
}

func TestPostgresMigrateIsIdempotent(t *testing.T) {
	opts := testDatabase(t, true)
	for i := 0; i < 2; i++ {
		s, err := OpenPostgres(context.Background(), opts)
		require.NoError(t, err, "open %d", i+1)
		s.Close()
	}
}

func TestPostgresCreatesTheMonthOfARunOnDemand(t *testing.T) {
	s := openTestPostgres(t, true)
	ctx := context.Background()
	later := newRun("muster", "a", StatusQueued, t0.AddDate(0, 5, 0))
	require.NoError(t, s.Create(ctx, later, Event{RunID: later.ID, Namespace: "muster", Workflow: "a", Type: EventStarted, At: later.CreatedAt}),
		"a run of a month without partitions gets them")
	events, err := s.Events(ctx, EventFilter{RunID: later.ID})
	require.NoError(t, err)
	assert.Len(t, events, 1)
}

func TestPostgresPruneDropsMonthsWithoutRuns(t *testing.T) {
	s := openTestPostgres(t, true)
	ctx := context.Background()
	old := newRun("muster", "a", StatusCompleted, t0.AddDate(0, -3, 0))
	old.EndedAt = at(old.CreatedAt.Add(time.Minute))
	kept := newRun("muster", "a", StatusWaiting, t0.AddDate(0, -2, 0))
	for _, r := range []*Run{old, kept} {
		require.NoError(t, s.Create(ctx, r, Event{RunID: r.ID, Namespace: "muster", Workflow: "a", Type: EventStarted, At: r.CreatedAt}))
	}
	partitions := func() map[string]bool {
		rows, err := s.pool.Query(ctx, `SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
			JOIN pg_class p ON p.oid = i.inhparent WHERE p.relname = $1`, eventsTable)
		require.NoError(t, err)
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		set := map[string]bool{}
		for _, n := range names {
			set[n] = true
		}
		return set
	}
	oldMonth := partitionName(eventsTable, monthStart(old.CreatedAt))
	keptMonth := partitionName(eventsTable, monthStart(kept.CreatedAt))
	require.True(t, partitions()[oldMonth])

	deleted, err := s.Prune(ctx, t0.AddDate(0, 0, -30))
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	got := partitions()
	assert.False(t, got[oldMonth], "a month whose runs are all gone is dropped")
	assert.True(t, got[keptMonth], "a month with an open run stays")
	assert.True(t, got[partitionName(eventsTable, monthStart(t0))])
	assert.True(t, got[partitionName(eventsTable, monthStart(t0).AddDate(0, 1, 0))], "next month is ready")
}

func TestQualified(t *testing.T) {
	assert.Equal(t, "r.id::text, r.namespace, r.workflow", qualified("r", "id::text, namespace,\n\tworkflow"))
}

func TestPartitionMonth(t *testing.T) {
	month, ok := partitionMonth(stepsTable, partitionName(stepsTable, t0))
	require.True(t, ok)
	assert.Equal(t, monthStart(t0), month)
	_, ok = partitionMonth(stepsTable, eventsTable+"_p202612")
	assert.False(t, ok)
}
