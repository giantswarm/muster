package runstore

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/giantswarm/muster/v5/internal/workflow/runstore/pgtest"
)

// testDatabase creates a database owned by a role of its own and returns its
// options: with separateRoles, a second login that owns nothing is the
// runtime role and the owner applies the schema.
func testDatabase(t *testing.T, separateRoles bool) PostgresOptions {
	t.Helper()
	owner, runtime := pgtest.Database(t, separateRoles)
	opts := PostgresOptions{DSN: owner, Now: func() time.Time { return t0 }}
	if separateRoles {
		opts.DSN, opts.MigrateDSN = runtime, owner
	}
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

func TestPostgresPoolsTraceOperationsWithoutSQLOrArguments(t *testing.T) {
	options := testDatabase(t, true)
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, provider.Shutdown(context.WithoutCancel(t.Context())))
	})
	for _, dsn := range []string{options.DSN, options.MigrateDSN} {
		pool, err := openPostgresPool(t.Context(), dsn)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		ctx, parent := provider.Tracer("test").Start(t.Context(), "workflow")
		_, err = pool.Exec(ctx, "SELECT $1::text /* private-query */", "private-argument")
		parent.End()
		require.NoError(t, err)
		var querySpans int
		for _, span := range recorder.Ended() {
			if span.SpanKind() != trace.SpanKindClient || span.Parent().SpanID() != parent.SpanContext().SpanID() {
				continue
			}
			querySpans++
			require.NotContains(t, span.Name(), "private-query")
			for _, attr := range span.Attributes() {
				require.NotContains(t, string(attr.Key), "db.query.text")
				require.NotContains(t, attr.Value.String(), "private-query")
				require.NotContains(t, attr.Value.String(), "private-argument")
			}
		}
		require.Positive(t, querySpans)
	}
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
