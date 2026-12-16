package runstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/giantswarm/muster/v5/pkg/observability"
)

// The tables of the run store.
const (
	runsTable          = "workflow_runs"
	stepsTable         = "workflow_run_steps"
	eventsTable        = "workflow_run_events"
	eventsSeq          = "workflow_run_events_seq"
	prunedTable        = "workflow_run_events_pruned"
	subscriptionsTable = "event_subscriptions"
	deliveriesTable    = "event_deliveries"
	schemaTable        = "workflow_run_store_schema"
)

// openStatuses is the SQL list of the statuses of an open run.
const openStatuses = `('queued', 'running', 'waiting')`

// The advisory locks the run store takes, so replicas starting or
// maintaining at once do not apply the same change twice. The class keeps
// them apart from other programs sharing the database; its bytes spell
// "must".
const (
	lockClass       = 0x6d757374
	migrateLockKey  = 1
	maintainLockKey = 2
	// workflowLockClass keys the lock of one workflow in one namespace
	// (lockWorkflows) by a hash of the two.
	workflowLockClass = lockClass + 1
)

// migrations are the schema's versions in order; a database at version n has
// applied migrations[:n]. A released migration is never edited: a change is
// a new one at the end.
var migrations = []string{
	// 1: runs, their steps and their events. Steps and events are
	// partitioned by the month their run was created in, so retention drops
	// a month once none of its runs is left (maintain).
	`CREATE TABLE ` + runsTable + ` (
		id               uuid        PRIMARY KEY,
		namespace        text        NOT NULL,
		workflow         text        NOT NULL,
		spec             jsonb       NOT NULL,
		subject          text,
		parent_id        uuid,
		status           text        NOT NULL,
		input            jsonb,
		result           jsonb,
		error            text,
		started_by       text,
		starter          jsonb       NOT NULL,
		created_at       timestamptz NOT NULL,
		started_at       timestamptz,
		ended_at         timestamptz,
		wake_at          timestamptz,
		lease_owner      text,
		lease_until      timestamptz,
		cancel_requested boolean     NOT NULL DEFAULT false,
		state            jsonb,
		truncated        boolean     NOT NULL DEFAULT false,
		due_at           timestamptz GENERATED ALWAYS AS (CASE status
			WHEN 'queued' THEN coalesce(wake_at, created_at)
			WHEN 'waiting' THEN wake_at
			WHEN 'running' THEN lease_until END) STORED
	);
	CREATE INDEX workflow_runs_by_namespace ON ` + runsTable + ` (namespace, created_at DESC, id DESC);
	CREATE INDEX workflow_runs_by_workflow ON ` + runsTable + ` (namespace, workflow, created_at DESC, id DESC);
	CREATE INDEX workflow_runs_by_status ON ` + runsTable + ` (namespace, status, created_at DESC, id DESC);
	CREATE INDEX workflow_runs_by_subject ON ` + runsTable + ` (subject, created_at DESC, id DESC) WHERE subject IS NOT NULL;
	CREATE INDEX workflow_runs_by_starter ON ` + runsTable + ` (started_by, created_at DESC, id DESC) WHERE started_by IS NOT NULL;
	CREATE INDEX workflow_runs_by_parent ON ` + runsTable + ` (parent_id) WHERE parent_id IS NOT NULL;
	CREATE INDEX workflow_runs_due ON ` + runsTable + ` (due_at) WHERE due_at IS NOT NULL;
	CREATE INDEX workflow_runs_ended ON ` + runsTable + ` (ended_at) WHERE ended_at IS NOT NULL;
	CREATE INDEX workflow_runs_created ON ` + runsTable + ` (created_at);

	CREATE TABLE ` + stepsTable + ` (
		run_id         uuid        NOT NULL,
		run_created_at timestamptz NOT NULL,
		seq            integer     NOT NULL,
		step_id        text        NOT NULL,
		tool           text,
		status         text        NOT NULL,
		attempt        integer     NOT NULL,
		started_at     timestamptz,
		ended_at       timestamptz,
		input          jsonb,
		result         jsonb,
		error          text,
		stored_as      text,
		truncated      boolean     NOT NULL DEFAULT false,
		PRIMARY KEY (run_id, seq, run_created_at)
	) PARTITION BY RANGE (run_created_at);

	CREATE SEQUENCE ` + eventsSeq + `;
	CREATE TABLE ` + eventsTable + ` (
		seq            bigint      NOT NULL DEFAULT nextval('` + eventsSeq + `'),
		run_id         uuid        NOT NULL,
		run_created_at timestamptz NOT NULL,
		namespace      text        NOT NULL,
		workflow       text        NOT NULL,
		type           text        NOT NULL,
		at             timestamptz NOT NULL,
		data           jsonb,
		PRIMARY KEY (seq, run_created_at)
	) PARTITION BY RANGE (run_created_at);
	CREATE INDEX workflow_run_events_by_run ON ` + eventsTable + ` (run_id, seq);`,

	// 2: what a reader needs to follow the run events without missing one.
	// Each event keeps the transaction that appended it, so readers go in
	// transaction order and stop before the oldest transaction still open
	// (EventPosition); events appended before this version count as the
	// oldest. The pruned table keeps the position of the newest event
	// retention deleted, so a reader behind it learns it missed events.
	`ALTER TABLE ` + eventsTable + ` ADD COLUMN xid xid8 NOT NULL DEFAULT '0';
	ALTER TABLE ` + eventsTable + ` ALTER COLUMN xid SET DEFAULT pg_current_xact_id();
	CREATE INDEX workflow_run_events_by_position ON ` + eventsTable + ` (xid, seq);
	CREATE INDEX workflow_run_events_by_time ON ` + eventsTable + ` (at);
	CREATE TABLE ` + prunedTable + ` (
		singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
		xid       xid8    NOT NULL,
		seq       bigint  NOT NULL
	);
	INSERT INTO ` + prunedTable + ` (xid, seq) VALUES ('0', 0);`,

	// 3: concurrency limits, event subscriptions and their deliveries. A
	// run keeps the keys of its limits and, while a limit holds it back,
	// why: a held run is not due. It keeps the subscriptions whose
	// occurrences it receives. A subscription is shared by key and leased
	// to the replica that polls it; a delivery records an occurrence once.
	`ALTER TABLE ` + runsTable + ` ADD COLUMN limit_keys text[], ADD COLUMN limits jsonb,
		ADD COLUMN held text, ADD COLUMN subscriptions uuid[];
	ALTER TABLE ` + runsTable + ` DROP COLUMN due_at;
	ALTER TABLE ` + runsTable + ` ADD COLUMN due_at timestamptz GENERATED ALWAYS AS (CASE status
		WHEN 'queued' THEN CASE WHEN held IS NULL THEN coalesce(wake_at, created_at) END
		WHEN 'waiting' THEN wake_at
		WHEN 'running' THEN lease_until END) STORED;
	CREATE INDEX workflow_runs_due ON ` + runsTable + ` (due_at) WHERE due_at IS NOT NULL;
	CREATE INDEX workflow_runs_open_subject ON ` + runsTable + ` (namespace, workflow, subject)
		WHERE subject IS NOT NULL AND status IN ` + openStatuses + `;
	CREATE INDEX workflow_runs_admitted ON ` + runsTable + ` USING gin (limit_keys)
		WHERE held IS NULL AND status IN ` + openStatuses + `;
	CREATE INDEX workflow_runs_held ON ` + runsTable + ` (namespace, workflow, created_at) WHERE held IS NOT NULL;
	CREATE INDEX workflow_runs_subscribed ON ` + runsTable + ` USING gin (subscriptions) WHERE status IN ` + openStatuses + `;

	CREATE TABLE ` + subscriptionsTable + ` (
		id               uuid        PRIMARY KEY,
		key              text        NOT NULL UNIQUE,
		namespace        text        NOT NULL,
		event            text        NOT NULL,
		arguments        jsonb       NOT NULL,
		starter          jsonb       NOT NULL,
		cursor           text,
		next_poll_at     timestamptz NOT NULL,
		last_success_at  timestamptz,
		condition        text        NOT NULL,
		condition_since  timestamptz,
		condition_reason text,
		failures         integer     NOT NULL DEFAULT 0,
		used_at          timestamptz NOT NULL,
		created_at       timestamptz NOT NULL,
		lease_owner      text,
		lease_until      timestamptz
	);
	CREATE INDEX event_subscriptions_due ON ` + subscriptionsTable + ` (next_poll_at);
	CREATE INDEX event_subscriptions_used ON ` + subscriptionsTable + ` (used_at);
	CREATE TABLE ` + deliveriesTable + ` (
		subscription_id uuid        NOT NULL,
		event_id        text        NOT NULL,
		delivered_at    timestamptz NOT NULL,
		PRIMARY KEY (subscription_id, event_id)
	);
	CREATE INDEX event_deliveries_by_time ON ` + deliveriesTable + ` (delivered_at);`,

	// 4: dry runs. A run keeps whether it is dry, which lists filter on; a
	// step a dry run held instead of calling its tool keeps what it would
	// have sent.
	`ALTER TABLE ` + runsTable + ` ADD COLUMN dry_run boolean NOT NULL DEFAULT false;
	CREATE INDEX workflow_runs_by_dry_run ON ` + runsTable + ` (namespace, dry_run, created_at DESC, id DESC);
	ALTER TABLE ` + stepsTable + ` ADD COLUMN held jsonb;`,

	// 5: the child run a waiting run waits for. A run that starts to wait
	// for a child that ended already is due at once; a child's end makes
	// its waiting parent due in the same transaction.
	`ALTER TABLE ` + runsTable + ` ADD COLUMN awaited_child uuid;`,
}

// SchemaVersion is the version of the schema this build writes.
func SchemaVersion() int { return len(migrations) }

// ErrSchemaNewer is returned when the database has applied migrations this
// build does not know: a newer muster has run against it.
var ErrSchemaNewer = errors.New("the workflow run store's schema is newer than this muster")

// migrate brings the schema to SchemaVersion. A database already there is
// only read, so muster may connect as a role that creates nothing once the
// schema owner has applied it. When runtimeRole names a separate login, it is
// granted what the run store does on every start. Replicas migrating at once
// serialise on an advisory lock; the second finds nothing left to do.
func migrate(ctx context.Context, pool *pgxpool.Pool, runtimeRole string) (migrationErr error) {
	ctx, span := otel.Tracer(observability.TracerName).Start(ctx, "postgres.migrate")
	defer func() {
		if migrationErr != nil {
			span.SetAttributes(attribute.String("error.type", fmt.Sprintf("%T", migrationErr)))
			span.SetStatus(codes.Error, "")
		}
		span.End()
	}()

	version, err := schemaVersion(ctx, pool)
	if err != nil {
		return err
	}
	if version > SchemaVersion() {
		return fmt.Errorf("%w: database at version %d, this build knows %d", ErrSchemaNewer, version, SchemaVersion())
	}
	if version == SchemaVersion() && runtimeRole == "" {
		return nil
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", lockClass, migrateLockKey); err != nil {
			return fmt.Errorf("failed to lock the workflow run store schema: %w", err)
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS `+schemaTable+` (
			version    integer     PRIMARY KEY,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
			return fmt.Errorf("failed to create %s: %w", schemaTable, err)
		}
		var applied int
		if err := tx.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM "+schemaTable).Scan(&applied); err != nil {
			return fmt.Errorf("failed to read the workflow run store schema version: %w", err)
		}
		if applied > SchemaVersion() {
			return fmt.Errorf("%w: database at version %d, this build knows %d", ErrSchemaNewer, applied, SchemaVersion())
		}
		for v := applied + 1; v <= SchemaVersion(); v++ {
			if _, err := tx.Exec(ctx, migrations[v-1]); err != nil {
				return fmt.Errorf("failed to apply workflow run store schema version %d: %w", v, err)
			}
			if _, err := tx.Exec(ctx, "INSERT INTO "+schemaTable+" (version) VALUES ($1)", v); err != nil {
				return fmt.Errorf("failed to record workflow run store schema version %d: %w", v, err)
			}
		}
		if runtimeRole == "" {
			return nil
		}
		role := pgx.Identifier{runtimeRole}.Sanitize()
		for _, grant := range []string{
			"GRANT SELECT, INSERT, UPDATE, DELETE ON " + runsTable + " TO " + role,
			"GRANT SELECT, INSERT ON " + stepsTable + ", " + eventsTable + " TO " + role,
			"GRANT USAGE ON SEQUENCE " + eventsSeq + " TO " + role,
			"GRANT SELECT, UPDATE ON " + prunedTable + " TO " + role,
			"GRANT SELECT, INSERT, UPDATE, DELETE ON " + subscriptionsTable + " TO " + role,
			"GRANT SELECT, INSERT, DELETE ON " + deliveriesTable + " TO " + role,
			"GRANT SELECT ON " + schemaTable + " TO " + role,
		} {
			if _, err := tx.Exec(ctx, grant); err != nil {
				return fmt.Errorf("failed to grant the runtime role access to the workflow run store: %w", err)
			}
		}
		return nil
	})
}

// schemaVersion returns the version the database's schema is at, 0 when it
// has none.
func schemaVersion(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", schemaTable).Scan(&exists); err != nil {
		return 0, fmt.Errorf("failed to look for the workflow run store schema: %w", err)
	}
	if !exists {
		return 0, nil
	}
	var version int
	if err := pool.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM "+schemaTable).Scan(&version); err != nil {
		return 0, fmt.Errorf("failed to read the workflow run store schema version: %w", err)
	}
	return version, nil
}
