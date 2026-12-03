package runstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/giantswarm/muster/v5/pkg/logging"
)

// pruneBatch is how many ended runs one DELETE removes, so retention never
// holds a long lock on the runs table.
const pruneBatch = 1000

// partitionedTables are the tables partitioned by the month their run was
// created in.
var partitionedTables = []string{stepsTable, eventsTable}

// monthStart is the first instant of t's month, in UTC.
func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// partitionName is the partition of table for the month starting at month.
func partitionName(table string, month time.Time) string {
	return fmt.Sprintf("%s_p%04d%02d", table, month.Year(), int(month.Month()))
}

// partitionMonth parses the month of a partition partitionName named, and
// false for any other table.
func partitionMonth(table, name string) (time.Time, bool) {
	suffix, ok := strings.CutPrefix(name, table+"_p")
	if !ok {
		return time.Time{}, false
	}
	month, err := time.Parse("200601", suffix)
	if err != nil {
		return time.Time{}, false
	}
	return month.UTC(), true
}

// ensurePartitions creates, as the schema's owner, the partitions of at's
// month and the next for every partitioned table.
func (p *Postgres) ensurePartitions(ctx context.Context, at time.Time) error {
	this := monthStart(at)
	months := []time.Time{this, this.AddDate(0, 1, 0)}
	return p.asOwner(ctx, func(owner *pgxpool.Pool) error {
		return pgx.BeginFunc(ctx, owner, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", lockClass, maintainLockKey); err != nil {
				return fmt.Errorf("failed to lock the workflow run store's partitions: %w", err)
			}
			for _, table := range partitionedTables {
				for _, month := range months {
					statement := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s')",
						pgx.Identifier{partitionName(table, month)}.Sanitize(), table,
						month.Format(time.RFC3339), month.AddDate(0, 1, 0).Format(time.RFC3339))
					if _, err := tx.Exec(ctx, statement); err != nil {
						return fmt.Errorf("failed to create partition %s: %w", partitionName(table, month), err)
					}
				}
			}
			return nil
		})
	})
}

// Prune implements Store. It deletes ended runs in batches, keeps the
// partitions of the current and next month, and drops, as the schema's owner,
// the partitions of months before cutoff whose runs are all gone. The events
// of a deleted run are no longer read (Events reads them with their run), so
// each batch raises the pruned position to its newest event.
func (p *Postgres) Prune(ctx context.Context, cutoff time.Time) (int, error) {
	deleted := 0
	for {
		var n int
		err := p.pool.QueryRow(ctx, `WITH deleted AS (
				DELETE FROM `+runsTable+` WHERE id IN (
					SELECT id FROM `+runsTable+` WHERE ended_at < $1 ORDER BY ended_at LIMIT $2)
				RETURNING id
			), newest AS (
				SELECT e.xid, e.seq FROM `+eventsTable+` e JOIN deleted d ON e.run_id = d.id
				ORDER BY e.xid DESC, e.seq DESC LIMIT 1
			), raised AS (
				UPDATE `+prunedTable+` p SET xid = n.xid, seq = n.seq FROM newest n
				WHERE (n.xid, n.seq) > (p.xid, p.seq)
			)
			SELECT count(*) FROM deleted`, cutoff, pruneBatch).Scan(&n)
		if err != nil {
			return deleted, fmt.Errorf("failed to delete ended workflow runs: %w", err)
		}
		deleted += n
		if n < pruneBatch {
			break
		}
	}
	if err := p.pruneDeliveries(ctx, cutoff); err != nil {
		return deleted, err
	}
	if err := p.ensurePartitions(ctx, p.opts.Now()); err != nil {
		return deleted, err
	}
	return deleted, p.dropPartitions(ctx, cutoff)
}

// dropPartitions drops the partitions of months that ended before cutoff and
// whose runs were all deleted: an open run, or one that ended after cutoff,
// keeps its month.
func (p *Postgres) dropPartitions(ctx context.Context, cutoff time.Time) error {
	return p.asOwner(ctx, func(owner *pgxpool.Pool) error {
		for _, table := range partitionedTables {
			rows, err := owner.Query(ctx, `SELECT c.relname FROM pg_inherits i
				JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_class t ON t.oid = i.inhparent
				WHERE t.relname = $1`, table)
			if err != nil {
				return fmt.Errorf("failed to list the partitions of %s: %w", table, err)
			}
			names, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return fmt.Errorf("failed to list the partitions of %s: %w", table, err)
			}
			for _, name := range names {
				month, ok := partitionMonth(table, name)
				if !ok || month.AddDate(0, 1, 0).After(cutoff) {
					continue
				}
				var left bool
				if err := owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+runsTable+`
					WHERE created_at >= $1 AND created_at < $2)`, month, month.AddDate(0, 1, 0)).Scan(&left); err != nil {
					return fmt.Errorf("failed to look for runs of partition %s: %w", name, err)
				}
				if left {
					continue
				}
				if _, err := owner.Exec(ctx, "DROP TABLE IF EXISTS "+pgx.Identifier{name}.Sanitize()); err != nil {
					return fmt.Errorf("failed to drop partition %s: %w", name, err)
				}
				logging.Info("WorkflowRunStore", "Dropped partition %s: every run of its month is past retention", name)
			}
		}
		return nil
	})
}
