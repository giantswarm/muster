package history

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

// TableName is the table that holds every run's history.
const TableName = "procedure_run_history"

// RevisionsTableName is the table that holds every accepted revision of a
// Procedure.
const RevisionsTableName = "procedure_revisions"

// schemaTable records which of the migrations below a database has applied.
const schemaTable = "procedure_run_history_schema"

// The advisory lock migrations run under, so two replicas starting at once
// don't both apply the same migration. The class keeps it apart from the
// locks of other programs sharing the database; its bytes spell "must".
const (
	lockClass      = 0x6d757374
	migrateLockKey = 0
)

// migrations are the schema's versions in order; a database at version n has
// applied migrations[:n]. A migration is never edited once released: a change
// is a new one at the end.
var migrations = []string{
	// 1: the history table, append-only.
	`CREATE TABLE ` + TableName + ` (
		run_uid         text        NOT NULL,
		seq             bigint      NOT NULL CHECK (seq > 0),
		at              timestamptz NOT NULL,
		namespace       text        NOT NULL,
		run_name        text        NOT NULL,
		procedure       text        NOT NULL,
		revision        text        NOT NULL,
		mode            text        NOT NULL,
		kind            text        NOT NULL,
		state           text,
		step            text,
		attempt         integer,
		tool            text,
		idempotency_key text,
		principal       text,
		outcome         text,
		arguments       jsonb,
		PRIMARY KEY (run_uid, seq)
	);
	CREATE INDEX procedure_run_history_by_name ON ` + TableName + ` (namespace, run_name);
	CREATE FUNCTION procedure_run_history_refuse() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		RAISE EXCEPTION 'permission denied for table %: its rows are never changed or removed', TG_TABLE_NAME
			USING ERRCODE = 'insufficient_privilege';
	END
	$$;
	CREATE TRIGGER procedure_run_history_no_update_or_delete
		BEFORE UPDATE OR DELETE ON ` + TableName + `
		FOR EACH ROW EXECUTE FUNCTION procedure_run_history_refuse();
	CREATE TRIGGER procedure_run_history_no_truncate
		BEFORE TRUNCATE ON ` + TableName + `
		FOR EACH STATEMENT EXECUTE FUNCTION procedure_run_history_refuse();
	REVOKE UPDATE, DELETE, TRUNCATE ON ` + TableName + ` FROM PUBLIC, CURRENT_USER;`,
	// 2: every accepted revision of a Procedure, so a run pinned to an old
	// one finds it after a restart or an upgrade. Append-only too.
	`CREATE TABLE ` + RevisionsTableName + ` (
		procedure_uid text        NOT NULL,
		generation    bigint      NOT NULL CHECK (generation > 0),
		namespace     text        NOT NULL,
		procedure     text        NOT NULL,
		spec          jsonb       NOT NULL,
		at            timestamptz NOT NULL,
		PRIMARY KEY (procedure_uid, generation)
	);
	CREATE TRIGGER procedure_revisions_no_update_or_delete
		BEFORE UPDATE OR DELETE ON ` + RevisionsTableName + `
		FOR EACH ROW EXECUTE FUNCTION procedure_run_history_refuse();
	CREATE TRIGGER procedure_revisions_no_truncate
		BEFORE TRUNCATE ON ` + RevisionsTableName + `
		FOR EACH STATEMENT EXECUTE FUNCTION procedure_run_history_refuse();
	REVOKE UPDATE, DELETE, TRUNCATE ON ` + RevisionsTableName + ` FROM PUBLIC, CURRENT_USER;`,
	// 3: dry-run held-write details: server, catalogue listing, tool hints and
	// observation versions.
	`ALTER TABLE ` + TableName + `
		ADD COLUMN server               text,
		ADD COLUMN listed               boolean,
		ADD COLUMN destructive_hint     boolean,
		ADD COLUMN idempotent_hint      boolean,
		ADD COLUMN observation_versions jsonb;`,
}

// SchemaVersion is the version of the schema this build writes.
func SchemaVersion() int { return len(migrations) }

// ErrSchemaNewer is returned by Migrate when the database has applied
// migrations this build doesn't know: a newer muster has run against it.
var ErrSchemaNewer = errors.New("history schema is newer than this muster")

// Migrate brings the database's history schema to SchemaVersion. A database
// that is already there is only read, so muster may connect as a role that
// can insert and select history rows but create nothing, once an
// administrator has applied the schema. Two processes migrating at once
// serialise on an advisory lock and the second finds nothing left to do.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	return migrate(ctx, pool, "")
}

// migrate grants the runtime login its privileges on every start when a
// separate owner is configured. Keep the grants under the migration lock:
// replicas starting together would otherwise update the same table ACLs.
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
	if version == SchemaVersion() && runtimeRole == "" {
		return nil
	}
	if version > SchemaVersion() {
		return fmt.Errorf("%w: database at version %d, this build knows %d", ErrSchemaNewer, version, SchemaVersion())
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", lockClass, migrateLockKey); err != nil {
			return fmt.Errorf("failed to lock the history schema: %w", err)
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS `+schemaTable+` (
			version    integer     PRIMARY KEY,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
			return fmt.Errorf("failed to create %s: %w", schemaTable, err)
		}
		var applied int
		if err := tx.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM "+schemaTable).Scan(&applied); err != nil {
			return fmt.Errorf("failed to read the history schema version: %w", err)
		}
		if applied > SchemaVersion() {
			return fmt.Errorf("%w: database at version %d, this build knows %d", ErrSchemaNewer, applied, SchemaVersion())
		}
		for v := applied + 1; v <= SchemaVersion(); v++ {
			if _, err := tx.Exec(ctx, migrations[v-1]); err != nil {
				return fmt.Errorf("failed to apply history schema version %d: %w", v, err)
			}
			if _, err := tx.Exec(ctx, "INSERT INTO "+schemaTable+" (version) VALUES ($1)", v); err != nil {
				return fmt.Errorf("failed to record history schema version %d: %w", v, err)
			}
		}
		if runtimeRole != "" {
			role := pgx.Identifier{runtimeRole}.Sanitize()
			if _, err := tx.Exec(ctx, "GRANT SELECT, INSERT ON "+TableName+", "+RevisionsTableName+" TO "+role); err != nil {
				return fmt.Errorf("failed to grant runtime access to history and revisions: %w", err)
			}
			if _, err := tx.Exec(ctx, "GRANT SELECT ON "+schemaTable+" TO "+role); err != nil {
				return fmt.Errorf("failed to grant runtime access to the history schema version: %w", err)
			}
		}
		return nil
	})
}

// schemaVersion returns the version the database's history schema is at, 0
// when it has none.
func schemaVersion(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", schemaTable).Scan(&exists); err != nil {
		return 0, fmt.Errorf("failed to look for the history schema: %w", err)
	}
	if !exists {
		return 0, nil
	}
	var version int
	if err := pool.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM "+schemaTable).Scan(&version); err != nil {
		return 0, fmt.Errorf("failed to read the history schema version: %w", err)
	}
	return version, nil
}
