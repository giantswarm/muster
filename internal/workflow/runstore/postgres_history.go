package runstore

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Steps implements Store.
func (p *Postgres) Steps(ctx context.Context, runID string) ([]Step, error) {
	if !isUUID(runID) {
		return nil, nil
	}
	rows, err := p.pool.Query(ctx, `SELECT run_id::text, seq, step_id, tool, status, attempt, started_at, ended_at,
		input, result, error, stored_as, truncated, held FROM `+stepsTable+` WHERE run_id = $1 ORDER BY seq`, runID)
	if err != nil {
		return nil, fmt.Errorf("failed to read the steps of workflow run %s: %w", runID, err)
	}
	steps, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Step, error) {
		var (
			s                       Step
			tool, errText, storedAs *string
			input, result, held     []byte
			started, ended          *time.Time
		)
		err := row.Scan(&s.RunID, &s.Seq, &s.StepID, &tool, &s.Status, &s.Attempt, &started, &ended,
			&input, &result, &errText, &storedAs, &s.Truncated, &held)
		s.Tool, s.Error, s.StoredAs = deref(tool), deref(errText), deref(storedAs)
		s.StartedAt, s.EndedAt = utc(started), utc(ended)
		s.Input, s.Result, s.Held = raw(input), raw(result), raw(held)
		return s, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read the steps of workflow run %s: %w", runID, err)
	}
	return steps, nil
}

// insertSteps appends steps of the run created at runCreated.
func insertSteps(ctx context.Context, tx pgx.Tx, runCreated time.Time, steps []Step) error {
	for _, s := range steps {
		if _, err := tx.Exec(ctx, `INSERT INTO `+stepsTable+` (run_id, run_created_at, seq, step_id, tool, status,
			attempt, started_at, ended_at, input, result, error, stored_as, truncated, held)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			s.RunID, runCreated, s.Seq, s.StepID, null(s.Tool), s.Status, s.Attempt, s.StartedAt, s.EndedAt,
			nullJSON(s.Input), nullJSON(s.Result), null(s.Error), null(s.StoredAs), s.Truncated, nullJSON(s.Held)); err != nil {
			return fmt.Errorf("failed to append step %d: %w", s.Seq, err)
		}
	}
	return nil
}

// OpenCounts implements Store.
func (p *Postgres) OpenCounts(ctx context.Context) ([]OpenCount, error) {
	rows, err := p.pool.Query(ctx, `SELECT namespace, workflow, status, dry_run, count(*) FROM `+runsTable+`
		WHERE status IN `+openStatuses+` GROUP BY namespace, workflow, status, dry_run`)
	if err != nil {
		return nil, fmt.Errorf("failed to count open workflow runs: %w", err)
	}
	counts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (OpenCount, error) {
		var (
			c      OpenCount
			status string
		)
		err := row.Scan(&c.Namespace, &c.Workflow, &status, &c.DryRun, &c.Count)
		c.Status = Status(status)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to count open workflow runs: %w", err)
	}
	return counts, nil
}
