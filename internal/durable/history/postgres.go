package history

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/giantswarm/muster/v5/pkg/observability"
)

// Postgres is the Store muster uses when it has a database: the history of
// every run, kept after the run's resource is gone.
type Postgres struct {
	pool *pgxpool.Pool
}

// Options identifies the runtime login and, optionally, the schema owner
// for the same database.
type Options struct {
	DSN        string
	MigrateDSN string
}

// OpenPostgres prepares the schema and returns a store connected as the
// runtime role. The caller closes it.
func OpenPostgres(ctx context.Context, opts Options) (*Postgres, error) {
	pool, err := openPostgresPool(ctx, opts.DSN)
	if err != nil {
		return nil, fmt.Errorf("failed to configure the history database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed to reach the history database: %w", err)
	}
	if opts.MigrateDSN == "" {
		err = Migrate(ctx, pool)
	} else {
		err = migrateAsOwner(ctx, opts.MigrateDSN, pool.Config().ConnConfig.User)
	}
	if err != nil {
		pool.Close()
		return nil, err
	}
	return &Postgres{pool: pool}, nil
}

// migrateAsOwner holds owner connections only while preparing the store.
func migrateAsOwner(ctx context.Context, dsn, runtimeRole string) error {
	owner, err := openPostgresPool(ctx, dsn)
	if err != nil {
		return fmt.Errorf("failed to configure the history migration connection: %w", err)
	}
	defer owner.Close()
	return migrate(ctx, owner, runtimeRole)
}

// Close releases the store's connections.
func (p *Postgres) Close() { p.pool.Close() }

// Ping reports whether the database answers.
func (p *Postgres) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }

// columns are the columns Append writes and List reads, in this order.
const columns = `run_uid, seq, at, namespace, run_name, procedure, revision, mode,
	kind, state, step, attempt, tool, server, listed, destructive_hint, idempotent_hint,
	idempotency_key, principal, outcome, arguments, observation_versions`

// appendSQL inserts one entry unless its run already has one at its
// sequence number. DO NOTHING needs no UPDATE privilege.
const appendSQL = `INSERT INTO ` + TableName + ` (` + columns + `)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
	ON CONFLICT (run_uid, seq) DO NOTHING`

// Append implements Store.
func (p *Postgres) Append(ctx context.Context, entries ...Entry) error {
	for _, e := range entries {
		if err := e.Validate(); err != nil {
			return err
		}
	}
	if len(entries) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, e := range entries {
		batch.Queue(appendSQL,
			e.RunUID, e.Seq, e.At, e.Namespace, e.Run, e.Procedure, e.Revision, e.Mode,
			string(e.Kind), null(e.State), null(e.Step), nullInt(e.Attempt), null(e.Tool),
			null(e.Server), e.Listed, e.Destructive, e.Idempotent,
			null(e.IdempotencyKey), null(e.Principal), null(e.Outcome), nullJSON(e.Arguments), nullJSON(e.ObservationVersions))
	}
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		return tx.SendBatch(ctx, batch).Close()
	})
	if err != nil {
		return fmt.Errorf("failed to append %d entries to the history of run %s: %w", len(entries), entries[0].RunUID, err)
	}
	return nil
}

// List implements Store.
func (p *Postgres) List(ctx context.Context, runUID string) ([]Entry, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+columns+` FROM `+TableName+` WHERE run_uid = $1 ORDER BY seq`, runUID)
	if err != nil {
		return nil, fmt.Errorf("failed to read the history of run %s: %w", runUID, err)
	}
	entries, err := pgx.CollectRows(rows, scanEntry)
	if err != nil {
		return nil, fmt.Errorf("failed to read the history of run %s: %w", runUID, err)
	}
	return entries, nil
}

// scanEntry reads one row of columns.
func scanEntry(row pgx.CollectableRow) (Entry, error) {
	var (
		e                                                                         Entry
		kind                                                                      string
		state, step, tool, server, key, principal, outcome, arguments, obsVersion *string
		listed, destructive, idempotent                                           *bool
		attempt                                                                   *int
	)
	if err := row.Scan(&e.RunUID, &e.Seq, &e.At, &e.Namespace, &e.Run, &e.Procedure, &e.Revision, &e.Mode,
		&kind, &state, &step, &attempt, &tool, &server, &listed, &destructive, &idempotent,
		&key, &principal, &outcome, &arguments, &obsVersion); err != nil {
		return Entry{}, err
	}
	e.Kind = Kind(kind)
	e.State, e.Step, e.Tool, e.Server = deref(state), deref(step), deref(tool), deref(server)
	e.Listed, e.Destructive, e.Idempotent = listed, destructive, idempotent
	e.IdempotencyKey, e.Principal, e.Outcome = deref(key), deref(principal), deref(outcome)
	if attempt != nil {
		e.Attempt = *attempt
	}
	if arguments != nil {
		e.Arguments = []byte(*arguments)
	}
	if obsVersion != nil {
		e.ObservationVersions = []byte(*obsVersion)
	}
	e.At = e.At.UTC()
	return e, nil
}

// null stores an empty string as SQL NULL, so a query reads "no state" as
// NULL rather than as a state named "".
func null(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

func nullJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
func openPostgresPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	config.ConnConfig.Tracer = observability.NewPostgresTracer()
	return pgxpool.NewWithConfig(ctx, config)
}
