package runstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresOptions name the database: the login muster runs as, and
// optionally the login that owns the schema.
type PostgresOptions struct {
	// DSN connects as muster's runtime role.
	DSN string
	// MigrateDSN connects as the schema's owner, which applies the
	// migrations and creates and drops the monthly partitions; the runtime
	// role then creates nothing. Without it the runtime role does both.
	MigrateDSN string
	// Now is the current time, for the partitions of the current and next
	// month; time.Now when nil.
	Now func() time.Time
}

// Postgres is the Store of replicas that share a database.
type Postgres struct {
	pool *pgxpool.Pool
	opts PostgresOptions
}

var _ Store = (*Postgres)(nil)

// OpenPostgres connects, applies the schema and creates the partitions of
// the current and next month. The caller closes the store.
func OpenPostgres(ctx context.Context, opts PostgresOptions) (*Postgres, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	pool, err := openPostgresPool(ctx, opts.DSN)
	if err != nil {
		return nil, fmt.Errorf("failed to configure the workflow run store's database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed to reach the workflow run store's database: %w", err)
	}
	p := &Postgres{pool: pool, opts: opts}
	err = p.asOwner(ctx, func(owner *pgxpool.Pool) error {
		runtimeRole := ""
		if owner != pool {
			runtimeRole = pool.Config().ConnConfig.User
		}
		return migrate(ctx, owner, runtimeRole)
	})
	if err == nil {
		err = p.ensurePartitions(ctx, opts.Now())
	}
	if err != nil {
		pool.Close()
		return nil, err
	}
	return p, nil
}

// asOwner runs f with a pool connected as the schema's owner: the runtime
// pool when no migrate DSN is configured, else a pool held only for f.
func (p *Postgres) asOwner(ctx context.Context, f func(*pgxpool.Pool) error) error {
	if p.opts.MigrateDSN == "" {
		return f(p.pool)
	}
	owner, err := openPostgresPool(ctx, p.opts.MigrateDSN)
	if err != nil {
		return fmt.Errorf("failed to configure the workflow run store's owner connection: %w", err)
	}
	defer owner.Close()
	return f(owner)
}

func openPostgresPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	config.ConnConfig.Tracer = otelpgx.NewTracer(
		otelpgx.WithDisableSQLStatementInAttributes(),
		otelpgx.WithDisableConnectionDetailsInAttributes(),
		otelpgx.WithSpanErrorFilter(func(error) bool { return false }),
	)
	return pgxpool.NewWithConfig(ctx, config)
}

// Close implements Store.
func (p *Postgres) Close() { p.pool.Close() }

// runColumns are the columns scanRun reads, in its order.
const runColumns = `id::text, namespace, workflow, spec, subject, parent_id::text, status, input, result,
	error, starter, created_at, started_at, ended_at, wake_at, lease_owner, lease_until,
	cancel_requested, state, truncated, limits, held, subscriptions::text[], dry_run, awaited_child::text`

// summaryColumns are runColumns without the payloads, for List.
const summaryColumns = `id::text, namespace, workflow, NULL::jsonb, subject, parent_id::text, status, NULL::jsonb,
	NULL::jsonb, error, starter, created_at, started_at, ended_at, wake_at, lease_owner, lease_until,
	cancel_requested, NULL::jsonb, truncated, NULL::jsonb, held, NULL::text[], dry_run, awaited_child::text`

// scanRun reads one row of runColumns or summaryColumns.
func scanRun(row pgx.CollectableRow) (*Run, error) {
	return scanRunFrom(row.Scan)
}

// scanRunFrom reads the columns of runColumns with scan.
func scanRunFrom(scan func(dest ...any) error) (*Run, error) {
	var (
		r                                                   Run
		subject, parent, errText, leaseOwner, held, awaited *string
		spec, input, result, starter, state, lims           []byte
		status                                              string
		started, ended, wake, leaseUntil                    *time.Time
		created                                             time.Time
		cancelRequested, truncated                          bool
	)
	if err := scan(&r.ID, &r.Namespace, &r.Workflow, &spec, &subject, &parent, &status, &input, &result,
		&errText, &starter, &created, &started, &ended, &wake, &leaseOwner, &leaseUntil,
		&cancelRequested, &state, &truncated, &lims, &held, &r.Subscriptions, &r.DryRun, &awaited); err != nil {
		return nil, err
	}
	r.Held, r.AwaitedChild = deref(held), deref(awaited)
	if len(lims) > 0 {
		if err := json.Unmarshal(lims, &r.Limits); err != nil {
			return nil, fmt.Errorf("run %s has unreadable limits: %w", r.ID, err)
		}
	}
	r.Spec, r.Input, r.Result, r.State = raw(spec), raw(input), raw(result), raw(state)
	r.Subject, r.ParentID, r.Error, r.LeaseOwner = deref(subject), deref(parent), deref(errText), deref(leaseOwner)
	r.Status = Status(status)
	r.CreatedAt = created.UTC()
	r.StartedAt, r.EndedAt, r.WakeAt, r.LeaseUntil = utc(started), utc(ended), utc(wake), utc(leaseUntil)
	r.CancelRequested, r.Truncated = cancelRequested, truncated
	if len(starter) > 0 {
		if err := json.Unmarshal(starter, &r.Starter); err != nil {
			return nil, fmt.Errorf("run %s has an unreadable starter: %w", r.ID, err)
		}
	}
	return &r, nil
}

// Create implements Store.
func (p *Postgres) Create(ctx context.Context, run *Run, events ...Event) error {
	err := p.inTx(ctx, run.CreatedAt, func(tx pgx.Tx) error {
		if needsAdmission(run) {
			if err := lockWorkflows(ctx, tx, run); err != nil {
				return err
			}
		}
		return insertRun(ctx, tx, run, events)
	})
	if err != nil {
		return fmt.Errorf("failed to create workflow run %s: %w", run.ID, err)
	}
	return nil
}

// insertRun inserts run, admitted or held (admitIn), and appends events for
// it in tx. The caller took the lock of a run that needs admission
// (lockWorkflows).
func insertRun(ctx context.Context, tx pgx.Tx, run *Run, events []Event) error {
	held, err := admitIn(ctx, tx, run)
	if err != nil {
		return err
	}
	if held {
		events = append(events, heldEvent(run, run.CreatedAt))
	}
	starter, err := json.Marshal(run.Starter)
	if err != nil {
		return fmt.Errorf("failed to encode the starter of run %s: %w", run.ID, err)
	}
	limits, err := limitsJSON(run)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO `+runsTable+` (id, namespace, workflow, spec, subject, parent_id,
		status, input, result, error, started_by, starter, created_at, started_at, ended_at, wake_at,
		lease_owner, lease_until, cancel_requested, state, truncated, limit_keys, limits, held, subscriptions, dry_run,
		awaited_child)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21,
			$22, $23, $24, $25::text[]::uuid[], $26, $27)`,
		run.ID, run.Namespace, run.Workflow, nullJSON(run.Spec), null(run.Subject), null(run.ParentID),
		string(run.Status), nullJSON(run.Input), nullJSON(run.Result), null(run.Error), null(run.Starter.Subject),
		string(starter), run.CreatedAt, run.StartedAt, run.EndedAt, run.WakeAt,
		null(run.LeaseOwner), run.LeaseUntil, run.CancelRequested, nullJSON(run.State), run.Truncated,
		limitKeys(run), limits, null(run.Held), nullSlice(run.Subscriptions), run.DryRun, null(awaitedChild(run)))
	if err != nil {
		return err
	}
	return insertEvents(ctx, tx, run.CreatedAt, events)
}

// inTx runs f in a transaction. A clock that crossed a month since the
// last maintenance has no partition for a run created at: the month is
// created and f runs again.
func (p *Postgres) inTx(ctx context.Context, at time.Time, f func(tx pgx.Tx) error) error {
	err := pgx.BeginFunc(ctx, p.pool, f)
	if isMissingPartition(err) {
		if err = p.ensurePartitions(ctx, at); err == nil {
			err = pgx.BeginFunc(ctx, p.pool, f)
		}
	}
	return err
}

// Get implements Store.
func (p *Postgres) Get(ctx context.Context, id string) (*Run, error) {
	if !isUUID(id) {
		return nil, ErrNotFound
	}
	rows, err := p.pool.Query(ctx, `SELECT `+runColumns+` FROM `+runsTable+` WHERE id = $1`, id)
	if err != nil {
		return nil, fmt.Errorf("failed to read workflow run %s: %w", id, err)
	}
	run, err := pgx.CollectExactlyOneRow(rows, scanRun)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read workflow run %s: %w", id, err)
	}
	return run, nil
}

// List implements Store.
func (p *Postgres) List(ctx context.Context, opts ListOptions) (Page, error) {
	limit := limitOf(opts.Limit)
	var (
		where []string
		args  []any
	)
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	visible := "namespace = ANY(" + arg(opts.Namespaces) + ")"
	if opts.StartedBy != "" {
		visible = "(" + visible + " OR started_by = " + arg(opts.StartedBy) + ")"
	}
	where = append(where, visible)
	if opts.Workflow != "" {
		where = append(where, "workflow = "+arg(opts.Workflow))
	}
	if opts.Status != "" {
		where = append(where, "status = "+arg(string(opts.Status)))
	}
	if opts.Subject != "" {
		where = append(where, "subject = "+arg(opts.Subject))
	}
	if opts.ParentID != "" {
		if !isUUID(opts.ParentID) {
			return Page{}, nil
		}
		where = append(where, "parent_id = "+arg(opts.ParentID)+"::uuid")
	}
	if opts.DryRun != nil {
		where = append(where, "dry_run = "+arg(*opts.DryRun))
	}
	if opts.After != "" {
		c, err := decodeCursor(opts.After)
		if err != nil {
			return Page{}, err
		}
		where = append(where, "(created_at, id) < ("+arg(c.createdAt)+", "+arg(c.id)+"::uuid)")
	}
	query := `SELECT ` + summaryColumns + ` FROM ` + runsTable + ` WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY created_at DESC, id DESC LIMIT ` + arg(limit+1)
	rows, err := p.pool.Query(ctx, query, args...)
	if err != nil {
		return Page{}, fmt.Errorf("failed to list workflow runs: %w", err)
	}
	runs, err := pgx.CollectRows(rows, scanRun)
	if err != nil {
		return Page{}, fmt.Errorf("failed to list workflow runs: %w", err)
	}
	page := Page{Runs: runs}
	if len(runs) > limit {
		page.Runs = runs[:limit]
		last := page.Runs[limit-1]
		page.Next = cursor{createdAt: last.CreatedAt, id: last.ID}.encode()
	}
	return page, nil
}

// isMissingPartition reports whether err is Postgres refusing a row no
// partition takes.
func isMissingPartition(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514" && strings.Contains(pgErr.Message, "no partition")
}

func null(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullJSON(b json.RawMessage) *string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	return &s
}

// nullSlice is nil for an empty slice, which Postgres keeps as NULL.
func nullSlice(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func raw(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	return json.RawMessage(b)
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

// isUUID reports whether s has the form of a UUID, so a malformed ID is not
// found rather than an error from the database.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
				return false
			}
		}
	}
	return true
}
